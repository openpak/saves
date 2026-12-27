package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The consumer clouds. Each is reached with a token the player granted through the provider's
// consent page; nothing here needs a client SDK, only REST APIs and token endpoints. Scopes are
// the narrowest app-folder permissions available: Google's drive.file, Microsoft's
// Files.ReadWrite.AppFolder, Dropbox's App folder, and pCloud's dedicated OpenPak Saves folder.
//
// Endpoints are variables so a test can stand in for the provider.
var (
	GoogleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	GoogleTokenURL    = "https://oauth2.googleapis.com/token"
	GoogleAPI         = "https://www.googleapis.com"
	GoogleScope       = "https://www.googleapis.com/auth/drive.file https://www.googleapis.com/auth/userinfo.email"
	MicrosoftAuth     = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	MicrosoftToken    = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	GraphAPI          = "https://graph.microsoft.com/v1.0"
	MicrosoftScope    = "offline_access Files.ReadWrite.AppFolder User.Read"
	DropboxAuthURL    = "https://www.dropbox.com/oauth2/authorize"
	DropboxTokenURL   = "https://api.dropboxapi.com/oauth2/token"
	DropboxAPI        = "https://api.dropboxapi.com"
	DropboxContentAPI = "https://content.dropboxapi.com"
	PCloudAuthURL     = "https://my.pcloud.com/oauth2/authorize"
	PCloudUSAPI       = "https://api.pcloud.com"
	PCloudEUAPI       = "https://eapi.pcloud.com"
	PCloudDownloadURL = defaultPCloudDownloadURL
	oauthHTTPClient   = &http.Client{Timeout: 10 * time.Minute}
)

func defaultPCloudDownloadURL(host, path string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h != "pcloud.com" && !strings.HasSuffix(h, ".pcloud.com") {
		return "", fmt.Errorf("pcloud: unexpected download host %q", host)
	}
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("pcloud: unexpected download path %q", path)
	}
	return "https://" + h + path, nil
}

// normalizePCloudLocation maps pCloud's callback locationid/hostname onto a fixed region tag
// ("us" or "eu") so user-supplied callback query params can never direct requests to arbitrary hosts.
func normalizePCloudLocation(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "2", "eu", "eapi.pcloud.com":
		return "eu"
	default:
		return "us"
	}
}

func pcloudBaseURL(loc string) string {
	if normalizePCloudLocation(loc) == "eu" {
		return PCloudEUAPI
	}
	return PCloudUSAPI
}

// AuthURL is the consent page a player is sent to. state is the website's CSRF token.
func (p Providers) AuthURL(kind, redirectURI, state string) (string, error) {
	q := url.Values{"response_type": {"code"}, "redirect_uri": {redirectURI}, "state": {state}}
	switch kind {
	case KindGoogle:
		if p.GoogleClientID == "" {
			return "", errors.New("Google Drive is not enabled on this deployment")
		}
		q.Set("client_id", p.GoogleClientID)
		q.Set("scope", GoogleScope)
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
		return GoogleAuthURL + "?" + q.Encode(), nil
	case KindOneDrive:
		if p.MicrosoftClientID == "" {
			return "", errors.New("OneDrive is not enabled on this deployment")
		}
		q.Set("client_id", p.MicrosoftClientID)
		q.Set("scope", MicrosoftScope)
		q.Set("response_mode", "query")
		return MicrosoftAuth + "?" + q.Encode(), nil
	case KindDropbox:
		if p.DropboxClientID == "" {
			return "", errors.New("Dropbox is not enabled on this deployment")
		}
		q.Set("client_id", p.DropboxClientID)
		q.Set("token_access_type", "offline")
		return DropboxAuthURL + "?" + q.Encode(), nil
	case KindPCloud:
		if p.PCloudClientID == "" {
			return "", errors.New("pCloud is not enabled on this deployment")
		}
		q.Set("client_id", p.PCloudClientID)
		return PCloudAuthURL + "?" + q.Encode(), nil
	}
	return "", fmt.Errorf("unknown provider %q", kind)
}

func (p Providers) tokenEndpoint(kind string) (endpoint, id, secret string, err error) {
	return p.tokenEndpointAt(kind, "")
}

func (p Providers) tokenEndpointAt(kind, loc string) (endpoint, id, secret string, err error) {
	switch kind {
	case KindGoogle:
		if p.GoogleClientID == "" {
			return "", "", "", errors.New("Google Drive is not enabled on this deployment")
		}
		return GoogleTokenURL, p.GoogleClientID, p.GoogleClientSecret, nil
	case KindOneDrive:
		if p.MicrosoftClientID == "" {
			return "", "", "", errors.New("OneDrive is not enabled on this deployment")
		}
		return MicrosoftToken, p.MicrosoftClientID, p.MicrosoftClientSecret, nil
	case KindDropbox:
		if p.DropboxClientID == "" {
			return "", "", "", errors.New("Dropbox is not enabled on this deployment")
		}
		return DropboxTokenURL, p.DropboxClientID, p.DropboxClientSecret, nil
	case KindPCloud:
		if p.PCloudClientID == "" {
			return "", "", "", errors.New("pCloud is not enabled on this deployment")
		}
		return pcloudBaseURL(loc) + "/oauth2_token", p.PCloudClientID, p.PCloudClientSecret, nil
	}
	return "", "", "", fmt.Errorf("unknown provider %q", kind)
}

type tokenReply struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
	Result       int    `json:"result"`     // pCloud non-zero error code
	LocationID   int    `json:"locationid"` // pCloud region (1=US, 2=EU)
}

func postForm(ctx context.Context, endpoint string, form url.Values) (tokenReply, error) {
	var out tokenReply
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return out, fmt.Errorf("token endpoint: %s", resp.Status)
	}
	if out.Error != "" {
		if out.ErrorDesc != "" {
			return out, fmt.Errorf("%s: %s", out.Error, out.ErrorDesc)
		}
		return out, errors.New(out.Error)
	}
	if out.Result != 0 {
		return out, fmt.Errorf("token endpoint: error %d", out.Result)
	}
	if out.AccessToken == "" {
		return out, errors.New("token endpoint answered without a token")
	}
	return out, nil
}

// Exchange turns the code the consent page sent back into an OAuthConfig, and asks the
// provider who the account is so the settings page can say.
func (p Providers) Exchange(ctx context.Context, kind, code, redirectURI string) (OAuthConfig, error) {
	return p.ExchangeWithLocation(ctx, kind, code, redirectURI, "")
}

// ExchangeWithLocation is Exchange with an optional provider region hint (used by pCloud's
// locationid/hostname callback parameter).
func (p Providers) ExchangeWithLocation(ctx context.Context, kind, code, redirectURI, location string) (OAuthConfig, error) {
	endpoint, id, secret, err := p.tokenEndpointAt(kind, location)
	if err != nil {
		return OAuthConfig{}, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}, "client_id": {id}, "client_secret": {secret}}
	if kind == KindOneDrive {
		form.Set("scope", MicrosoftScope)
	}
	if kind == KindPCloud {
		form = url.Values{"client_id": {id}, "client_secret": {secret}, "code": {code}}
	}
	tok, err := postForm(ctx, endpoint, form)
	if err != nil {
		return OAuthConfig{}, err
	}
	if kind == KindPCloud {
		loc := normalizePCloudLocation(location)
		if tok.LocationID == 2 {
			loc = "eu"
		} else if tok.LocationID == 1 && location == "" {
			loc = "us"
		}
		cfg := OAuthConfig{Provider: kind, RefreshToken: tok.AccessToken, Location: loc}
		cfg.Account = whoAmI(ctx, kind, tok.AccessToken, loc)
		return cfg, nil
	}
	if tok.RefreshToken == "" {
		return OAuthConfig{}, errors.New("the provider issued no refresh token; revoke OpenPak in your account and connect again")
	}
	cfg := OAuthConfig{Provider: kind, RefreshToken: tok.RefreshToken}
	cfg.Account = whoAmI(ctx, kind, tok.AccessToken, "")
	return cfg, nil
}

func whoAmI(ctx context.Context, kind, access, location string) string {
	method := http.MethodGet
	var target string
	switch kind {
	case KindGoogle:
		target = GoogleAPI + "/oauth2/v3/userinfo"
	case KindOneDrive:
		target = GraphAPI + "/me"
	case KindDropbox:
		method = http.MethodPost
		target = DropboxAPI + "/2/users/get_current_account"
	case KindPCloud:
		target = pcloudBaseURL(location) + "/userinfo"
	default:
		return ""
	}
	req, _ := http.NewRequestWithContext(ctx, method, target, nil)
	req.Header.Set("Authorization", "Bearer "+access)
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var info struct {
		Email             string `json:"email"`
		UserPrincipalName string `json:"userPrincipalName"`
		Mail              string `json:"mail"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&info)
	for _, s := range []string{info.Email, info.Mail, info.UserPrincipalName} {
		if s != "" {
			return s
		}
	}
	return ""
}

// oauthBackend holds a refreshable access token for one provider.
type oauthBackend struct {
	kind     string
	cfg      OAuthConfig
	p        Providers
	mu       sync.Mutex
	folderMu sync.Mutex
	access   string
	expires  time.Time
	rotated  func(OAuthConfig)
	folderID string // Google: the "OpenPak saves" folder, found or created once
}

func NewOAuthBackend(kind string, cfg OAuthConfig, p Providers) (Backend, error) {
	if cfg.RefreshToken == "" {
		return nil, errors.New("no account connected")
	}
	if _, _, _, err := p.tokenEndpoint(kind); err != nil {
		return nil, err
	}
	return &oauthBackend{kind: kind, cfg: cfg, p: p}, nil
}

// Rotator is a backend whose credential the provider may replace behind our back.
type Rotator interface{ OnRotate(func(OAuthConfig)) }

// OnRotate registers what to do when the provider hands back a replacement refresh token.
// The refresh token is the whole credential: Microsoft issues a new one on every refresh and
// retires the old one, so a replacement that is never stored is a connection that works until
// the next restart and then does not.
func (o *oauthBackend) OnRotate(f func(OAuthConfig)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rotated = f
}

func (o *oauthBackend) token(ctx context.Context) (string, error) {
	if o.kind == KindPCloud {
		return o.cfg.RefreshToken, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.access != "" && time.Now().Before(o.expires.Add(-time.Minute)) {
		return o.access, nil
	}
	endpoint, id, secret, err := o.p.tokenEndpointAt(o.kind, o.cfg.Location)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {o.cfg.RefreshToken}, "client_id": {id}, "client_secret": {secret}}
	if o.kind == KindOneDrive {
		form.Set("scope", MicrosoftScope)
	}
	tok, err := postForm(ctx, endpoint, form)
	if err != nil {
		return "", fmt.Errorf("refresh: %w", err)
	}
	o.access, o.expires = tok.AccessToken, time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second)
	if tok.RefreshToken != "" && tok.RefreshToken != o.cfg.RefreshToken {
		o.cfg.RefreshToken = tok.RefreshToken
		if o.rotated != nil {
			o.rotated(o.cfg)
		}
	}
	return o.access, nil
}

func (o *oauthBackend) invalidateToken() {
	o.mu.Lock()
	o.access = ""
	o.expires = time.Time{}
	o.mu.Unlock()
}

func (o *oauthBackend) invalidateFolder(id string) {
	o.mu.Lock()
	if id == "" || o.folderID == id {
		o.folderID = ""
	}
	o.mu.Unlock()
}

func (o *oauthBackend) req(ctx context.Context, method, target string, body io.Reader, size int64) (*http.Response, error) {
	resp, err := o.reqOnce(ctx, method, target, body, size, "")
	if err != nil || resp.StatusCode != http.StatusUnauthorized || body != nil {
		return resp, err
	}
	resp.Body.Close()
	o.invalidateToken()
	return o.reqOnce(ctx, method, target, nil, 0, "")
}

func (o *oauthBackend) reqBytes(ctx context.Context, method, target string, body []byte, contentType string) (*http.Response, error) {
	makeBody := func() io.Reader {
		if body == nil {
			return nil
		}
		return bytes.NewReader(body)
	}
	resp, err := o.reqOnce(ctx, method, target, makeBody(), int64(len(body)), contentType)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	resp.Body.Close()
	o.invalidateToken()
	return o.reqOnce(ctx, method, target, makeBody(), int64(len(body)), contentType)
}

func (o *oauthBackend) reqOnce(ctx context.Context, method, target string, body io.Reader, size int64, contentType string) (*http.Response, error) {
	access, err := o.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if body != nil && size >= 0 {
		req.ContentLength = size
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+access)
	return oauthHTTPClient.Do(req)
}

func (o *oauthBackend) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	switch o.kind {
	case KindOneDrive:
		return o.oneDrivePut(ctx, key, r, size)
	case KindDropbox:
		return o.dropboxPut(ctx, key, r, size)
	case KindPCloud:
		return o.pcloudPut(ctx, key, r, size)
	default:
		return o.drivePut(ctx, key, r, size)
	}
}

func (o *oauthBackend) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	switch o.kind {
	case KindOneDrive:
		return o.oneDriveGet(ctx, key)
	case KindDropbox:
		return o.dropboxGet(ctx, key)
	case KindPCloud:
		return o.pcloudGet(ctx, key)
	default:
		return o.driveGet(ctx, key)
	}
}

func (o *oauthBackend) Delete(ctx context.Context, key string) error {
	switch o.kind {
	case KindOneDrive:
		return o.oneDriveDelete(ctx, key)
	case KindDropbox:
		return o.dropboxDelete(ctx, key)
	case KindPCloud:
		return o.pcloudDelete(ctx, key)
	default:
		return o.driveDelete(ctx, key)
	}
}

func (o *oauthBackend) Stat(ctx context.Context, key string) (int64, error) {
	switch o.kind {
	case KindOneDrive:
		return o.oneDriveStat(ctx, key)
	case KindDropbox:
		return o.dropboxStat(ctx, key)
	case KindPCloud:
		return o.pcloudStat(ctx, key)
	default:
		return o.driveStat(ctx, key)
	}
}

// ---- Google Drive ----
//
// Drive has no paths, only names in folders. Every object is a file named by its full key
// inside one "OpenPak saves" folder, found by that name. drive.file lets the app see only what
// it created, which is exactly that folder.

const driveFolderName = "OpenPak saves"

var (
	// driveMultipartLimit caps one-shot multipart uploads (Google's hard limit is 5 MB).
	driveMultipartLimit int64 = 4 << 20
	// driveChunkSize is the resumable upload chunk size (must be a multiple of 256 KiB).
	driveChunkSize = 4 << 20
)

type driveFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size string `json:"size"`
}

func (o *oauthBackend) driveQuery(ctx context.Context, q string) ([]driveFile, error) {
	v := url.Values{
		"q":        {q},
		"fields":   {"files(id,name,size)"},
		"spaces":   {"drive"},
		"orderBy":  {"modifiedTime desc"},
		"pageSize": {"10"},
	}
	resp, err := o.req(ctx, http.MethodGet, GoogleAPI+"/drive/v3/files?"+v.Encode(), nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("drive list: %s", resp.Status)
	}
	var out struct {
		Files []driveFile `json:"files"`
	}
	return out.Files, json.NewDecoder(resp.Body).Decode(&out)
}

func driveQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

func (o *oauthBackend) driveFolder(ctx context.Context) (string, error) {
	o.mu.Lock()
	id := o.folderID
	o.mu.Unlock()
	if id != "" {
		return id, nil
	}
	o.folderMu.Lock()
	defer o.folderMu.Unlock()

	o.mu.Lock()
	id = o.folderID
	o.mu.Unlock()
	if id != "" {
		return id, nil
	}

	files, err := o.driveQuery(ctx, "name = "+driveQuote(driveFolderName)+" and mimeType = 'application/vnd.google-apps.folder' and trashed = false")
	if err != nil {
		return "", err
	}
	if len(files) > 0 {
		id = files[0].ID
	} else {
		body, _ := json.Marshal(map[string]any{"name": driveFolderName, "mimeType": "application/vnd.google-apps.folder"})
		resp, err := o.reqBytes(ctx, http.MethodPost, GoogleAPI+"/drive/v3/files?fields=id", body, "application/json; charset=UTF-8")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("drive folder: %s", resp.Status)
		}
		var f driveFile
		if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
			return "", err
		}
		id = f.ID
	}
	o.mu.Lock()
	o.folderID = id
	o.mu.Unlock()
	return id, nil
}

func (o *oauthBackend) driveFind(ctx context.Context, key string) (*driveFile, error) {
	folder, err := o.driveFolder(ctx)
	if err != nil {
		return nil, err
	}
	files, err := o.driveQuery(ctx, "name = "+driveQuote(key)+" and "+driveQuote(folder)+" in parents and trashed = false")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	return &files[0], nil
}

// drivePut uploads small known-length objects via multipart upload and everything else
// (above driveMultipartLimit or unknown length) via a Google Drive resumable upload session.
func (o *oauthBackend) drivePut(ctx context.Context, key string, r io.Reader, size int64) error {
	folder, err := o.driveFolder(ctx)
	if err != nil {
		return err
	}
	existing, err := o.driveFind(ctx, key)
	if err != nil {
		return err
	}
	if size >= 0 && size <= driveMultipartLimit {
		return o.drivePutMultipart(ctx, folder, existing, key, r, size)
	}
	return o.drivePutResumable(ctx, folder, existing, key, r, size)
}

func (o *oauthBackend) drivePutMultipart(ctx context.Context, folder string, existing *driveFile, key string, r io.Reader, size int64) error {
	access, err := o.token(ctx)
	if err != nil {
		return err
	}
	method, target := http.MethodPost, GoogleAPI+"/upload/drive/v3/files?uploadType=multipart&fields=id"
	if existing != nil {
		method, target = http.MethodPatch, GoogleAPI+"/upload/drive/v3/files/"+url.PathEscape(existing.ID)+"?uploadType=multipart&fields=id"
	}

	// Finish bounded multipart bodies before opening the Drive request. This
	// supplies Content-Length and keeps slow client reads off the upstream clock.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	meta := map[string]any{"name": key}
	if existing == nil {
		meta["parents"] = []string{folder}
	}
	part, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	if err != nil {
		return err
	}
	if err := json.NewEncoder(part).Encode(meta); err != nil {
		return err
	}
	data, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return err
	}
	n, err := io.Copy(data, io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("drive multipart: expected %d bytes, received %d", size, n)
	}
	if err := mw.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "multipart/related; boundary="+mw.Boundary())
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && existing == nil {
		o.invalidateFolder(folder)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("drive upload: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (o *oauthBackend) driveStartResumable(ctx context.Context, folder string, existing *driveFile, key string, size int64) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		method, target := http.MethodPost, GoogleAPI+"/upload/drive/v3/files?uploadType=resumable&fields=id"
		meta := map[string]any{"name": key}
		if existing != nil {
			method = http.MethodPatch
			target = GoogleAPI + "/upload/drive/v3/files/" + url.PathEscape(existing.ID) + "?uploadType=resumable&fields=id"
		} else {
			meta["parents"] = []string{folder}
		}
		body, _ := json.Marshal(meta)
		makeReq := func() (*http.Request, error) {
			access, err := o.token(ctx)
			if err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.ContentLength = int64(len(body))
			req.Header.Set("Authorization", "Bearer "+access)
			req.Header.Set("Content-Type", "application/json; charset=UTF-8")
			req.Header.Set("X-Upload-Content-Type", "application/octet-stream")
			if size >= 0 {
				req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
			}
			return req, nil
		}

		req, err := makeReq()
		if err != nil {
			return "", err
		}
		resp, err := oauthHTTPClient.Do(req)
		if err != nil {
			return "", err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			o.invalidateToken()
			req, err = makeReq()
			if err != nil {
				return "", err
			}
			resp, err = oauthHTTPClient.Do(req)
			if err != nil {
				return "", err
			}
		}
		loc := resp.Header.Get("Location")
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound && attempt == 0 {
			if existing != nil {
				existing = nil
				continue
			}
			o.invalidateFolder(folder)
			newFolder, ferr := o.driveFolder(ctx)
			if ferr != nil {
				return "", ferr
			}
			folder = newFolder
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("drive resumable init: %s %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		if loc == "" {
			return "", errors.New("drive resumable init: missing Location header")
		}
		if parsed, err := url.Parse(loc); err == nil && !parsed.IsAbs() {
			if base, berr := url.Parse(target); berr == nil {
				loc = base.ResolveReference(parsed).String()
			}
		}
		return loc, nil
	}
	return "", errors.New("drive resumable init: retry limit exceeded")
}

func (o *oauthBackend) drivePutResumable(ctx context.Context, folder string, existing *driveFile, key string, r io.Reader, size int64) error {
	sessionURL, err := o.driveStartResumable(ctx, folder, existing, key, size)
	if err != nil {
		return err
	}

	chunkSize := driveChunkSize
	if chunkSize <= 0 {
		chunkSize = 4 << 20
	}
	buf := make([]byte, chunkSize+1)
	var off int64
	var carry byte
	var hasCarry bool
	var srcEOF bool

	for {
		var start int
		if hasCarry {
			buf[0] = carry
			start = 1
			hasCarry = false
		}
		var n int
		if !srcEOF {
			rn, eof, rerr := readAtMost(r, buf[start:])
			if rerr != nil {
				return rerr
			}
			n = start + rn
			srcEOF = eof
		} else {
			n = start
		}

		isFinal := n <= chunkSize
		sendLen := n
		if !isFinal {
			sendLen = chunkSize
			carry = buf[chunkSize]
			hasCarry = true
		}

		if size >= 0 && off+int64(sendLen) > size {
			return fmt.Errorf("drive resumable upload: stream exceeded declared size %d", size)
		}

		var contentRange string
		var payload []byte
		if isFinal {
			total := off + int64(sendLen)
			if size >= 0 && total != size {
				return fmt.Errorf("drive resumable upload: stream ended at %d bytes, expected %d", total, size)
			}
			if sendLen == 0 {
				contentRange = fmt.Sprintf("bytes */%d", total)
				payload = nil
			} else {
				contentRange = fmt.Sprintf("bytes %d-%d/%d", off, total-1, total)
				payload = buf[:sendLen]
			}
		} else {
			totalSpec := "*"
			if size >= 0 {
				totalSpec = strconv.FormatInt(size, 10)
			}
			contentRange = fmt.Sprintf("bytes %d-%d/%s", off, off+int64(sendLen)-1, totalSpec)
			payload = buf[:sendLen]
		}

		var bodyReader io.Reader
		if len(payload) > 0 {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, bodyReader)
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", contentRange)

		resp, err := oauthHTTPClient.Do(req)
		if err != nil {
			return err
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()

		if isFinal {
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("drive resumable final chunk: %s %s", resp.Status, strings.TrimSpace(string(msg)))
			}
			return nil
		}
		if resp.StatusCode != http.StatusPermanentRedirect {
			return fmt.Errorf("drive resumable chunk: %s %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		off += int64(sendLen)
	}
}

func (o *oauthBackend) driveGet(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	f, err := o.driveFind(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if f == nil {
		return nil, 0, errors.New("not in Drive")
	}
	resp, err := o.req(ctx, http.MethodGet, GoogleAPI+"/drive/v3/files/"+url.PathEscape(f.ID)+"?alt=media", nil, 0)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("drive download: %s", resp.Status)
	}
	size, _ := strconv.ParseInt(f.Size, 10, 64)
	if resp.ContentLength >= 0 {
		size = resp.ContentLength
	}
	return resp.Body, size, nil
}

func (o *oauthBackend) driveDelete(ctx context.Context, key string) error {
	f, err := o.driveFind(ctx, key)
	if err != nil || f == nil {
		return err
	}
	resp, err := o.req(ctx, http.MethodDelete, GoogleAPI+"/drive/v3/files/"+url.PathEscape(f.ID), nil, 0)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("drive delete: %s", resp.Status)
	}
	return nil
}

func (o *oauthBackend) driveStat(ctx context.Context, key string) (int64, error) {
	f, err := o.driveFind(ctx, key)
	if err != nil {
		return 0, err
	}
	if f == nil {
		return 0, errors.New("not in Drive")
	}
	return strconv.ParseInt(f.Size, 10, 64)
}

// ---- OneDrive ----
//
// The app folder (approot) is a real path space, so a key is a path. Small bodies go up in one
// PUT; anything over four megabytes goes through an upload session in chunks, which is what
// Graph requires.

var (
	oneDriveSimpleLimit int64 = 4 << 20
	oneDriveChunk             = 10 << 20 // a multiple of 320 KiB, as Graph asks
)

func (o *oauthBackend) oneDriveItem(key string) string {
	parts := strings.Split(strings.Trim(key, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return GraphAPI + "/me/drive/special/approot:/" + strings.Join(parts, "/")
}

func (o *oauthBackend) oneDrivePut(ctx context.Context, key string, r io.Reader, size int64) error {
	if size >= 0 && size <= oneDriveSimpleLimit {
		resp, err := o.reqOnce(ctx, http.MethodPut, o.oneDriveItem(key)+":/content", r, size, "application/octet-stream")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("onedrive upload: %s %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		return nil
	}
	// The upload session needs the total size up front; a body of unknown length is read first.
	if size < 0 {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		size = int64(len(data))
		r = bytes.NewReader(data)
		if size <= oneDriveSimpleLimit {
			return o.oneDrivePut(ctx, key, r, size)
		}
	}
	body := []byte(`{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`)
	resp, err := o.reqBytes(ctx, http.MethodPost, o.oneDriveItem(key)+":/createUploadSession", body, "application/json")
	if err != nil {
		return err
	}
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode >= 300 || json.Unmarshal(raw, &session) != nil || session.UploadURL == "" {
		return fmt.Errorf("onedrive upload session: %s %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var off int64
	buf := make([]byte, oneDriveChunk)
	for off < size {
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return err
		}
		if n == 0 {
			break
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, session.UploadURL, bytes.NewReader(buf[:n]))
		if err != nil {
			return err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+int64(n)-1, size))
		cr, err := oauthHTTPClient.Do(req)
		if err != nil {
			return err
		}
		msg, _ := io.ReadAll(io.LimitReader(cr.Body, 512))
		cr.Body.Close()
		if cr.StatusCode >= 300 {
			return fmt.Errorf("onedrive chunk: %s %s", cr.Status, strings.TrimSpace(string(msg)))
		}
		off += int64(n)
	}
	return nil
}

func (o *oauthBackend) oneDriveGet(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	resp, err := o.req(ctx, http.MethodGet, o.oneDriveItem(key)+":/content", nil, 0)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("onedrive download: %s", resp.Status)
	}
	return resp.Body, resp.ContentLength, nil
}

func (o *oauthBackend) oneDriveDelete(ctx context.Context, key string) error {
	resp, err := o.req(ctx, http.MethodDelete, o.oneDriveItem(key), nil, 0)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("onedrive delete: %s", resp.Status)
	}
	return nil
}

func (o *oauthBackend) oneDriveStat(ctx context.Context, key string) (int64, error) {
	resp, err := o.req(ctx, http.MethodGet, o.oneDriveItem(key)+"?select=size", nil, 0)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("onedrive stat: %s", resp.Status)
	}
	var item struct {
		Size int64 `json:"size"`
	}
	return item.Size, json.NewDecoder(resp.Body).Decode(&item)
}

// ---- Dropbox ----
//
// An App folder Dropbox app owns a sandboxed /Apps/<name> root where every path starts with
// "/" and parent folders are created automatically. Small uploads use /2/files/upload; larger
// or unknown-length streams use chunked upload sessions (start / append_v2 / finish).

var (
	dropboxSimpleLimit int64 = 8 << 20
	dropboxChunkSize         = 8 << 20 // multiple of 4 MiB, as Dropbox recommends
)

func dropboxPath(key string) string {
	return "/" + strings.TrimLeft(key, "/")
}

func dropboxHeaderJSON(v any) string {
	b, _ := json.Marshal(v)
	var out strings.Builder
	out.Grow(len(b))
	for _, r := range string(b) {
		if r >= 0x7f {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func (o *oauthBackend) dropboxContentReq(ctx context.Context, endpoint string, arg any, body []byte) (*http.Response, error) {
	argHeader := dropboxHeaderJSON(arg)
	doOnce := func() (*http.Response, error) {
		access, err := o.token(ctx)
		if err != nil {
			return nil, err
		}
		var br io.Reader
		if body != nil {
			br = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, br)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+access)
		req.Header.Set("Dropbox-API-Arg", argHeader)
		if body != nil {
			req.ContentLength = int64(len(body))
			req.Header.Set("Content-Type", "application/octet-stream")
		}
		return oauthHTTPClient.Do(req)
	}
	resp, err := doOnce()
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	resp.Body.Close()
	o.invalidateToken()
	return doOnce()
}

func (o *oauthBackend) dropboxPut(ctx context.Context, key string, r io.Reader, size int64) error {
	if size >= 0 && size <= dropboxSimpleLimit {
		return o.dropboxPutSimple(ctx, key, r, size)
	}
	return o.dropboxPutSession(ctx, key, r)
}

func (o *oauthBackend) dropboxPutSimple(ctx context.Context, key string, r io.Reader, size int64) error {
	access, err := o.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, DropboxContentAPI+"/2/files/upload", r)
	if err != nil {
		return err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Dropbox-API-Arg", dropboxHeaderJSON(map[string]any{
		"path": dropboxPath(key),
		"mode": "overwrite",
		"mute": true,
	}))
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("dropbox upload: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (o *oauthBackend) dropboxPutSession(ctx context.Context, key string, r io.Reader) error {
	chunkSize := dropboxChunkSize
	if chunkSize <= 0 {
		chunkSize = 8 << 20
	}
	buf := make([]byte, chunkSize+1)
	var (
		sessionID string
		off       int64
		carry     byte
		hasCarry  bool
		srcEOF    bool
	)
	for {
		var start int
		if hasCarry {
			buf[0] = carry
			start = 1
			hasCarry = false
		}
		var n int
		if !srcEOF {
			rn, eof, rerr := readAtMost(r, buf[start:])
			if rerr != nil {
				return rerr
			}
			n = start + rn
			srcEOF = eof
		} else {
			n = start
		}
		isFinal := n <= chunkSize
		sendLen := n
		if !isFinal {
			sendLen = chunkSize
			carry = buf[chunkSize]
			hasCarry = true
		}
		chunk := buf[:sendLen]
		if sessionID == "" && isFinal {
			resp, err := o.dropboxContentReq(ctx, DropboxContentAPI+"/2/files/upload", map[string]any{
				"path": dropboxPath(key),
				"mode": "overwrite",
				"mute": true,
			}, chunk)
			if err != nil {
				return err
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("dropbox upload: %s %s", resp.Status, strings.TrimSpace(string(msg)))
			}
			return nil
		}
		if sessionID == "" {
			resp, err := o.dropboxContentReq(ctx, DropboxContentAPI+"/2/files/upload_session/start", map[string]any{"close": false}, chunk)
			if err != nil {
				return err
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("dropbox session start: %s %s", resp.Status, strings.TrimSpace(string(raw)))
			}
			var out struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(raw, &out); err != nil || out.SessionID == "" {
				return fmt.Errorf("dropbox session start: missing session_id")
			}
			sessionID = out.SessionID
			off += int64(sendLen)
			continue
		}
		if !isFinal {
			resp, err := o.dropboxContentReq(ctx, DropboxContentAPI+"/2/files/upload_session/append_v2", map[string]any{
				"cursor": map[string]any{"session_id": sessionID, "offset": off},
				"close":  false,
			}, chunk)
			if err != nil {
				return err
			}
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("dropbox session append: %s %s", resp.Status, strings.TrimSpace(string(msg)))
			}
			off += int64(sendLen)
			continue
		}
		resp, err := o.dropboxContentReq(ctx, DropboxContentAPI+"/2/files/upload_session/finish", map[string]any{
			"cursor": map[string]any{"session_id": sessionID, "offset": off},
			"commit": map[string]any{"path": dropboxPath(key), "mode": "overwrite", "mute": true},
		}, chunk)
		if err != nil {
			return err
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("dropbox session finish: %s %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		return nil
	}
}

func (o *oauthBackend) dropboxGet(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	resp, err := o.dropboxContentReq(ctx, DropboxContentAPI+"/2/files/download", map[string]any{"path": dropboxPath(key)}, nil)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, 0, fmt.Errorf("dropbox download: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	size := resp.ContentLength
	if size < 0 {
		var meta struct {
			Size int64 `json:"size"`
		}
		if json.Unmarshal([]byte(resp.Header.Get("Dropbox-API-Result")), &meta) == nil && meta.Size > 0 {
			size = meta.Size
		}
	}
	return resp.Body, size, nil
}

func (o *oauthBackend) dropboxDelete(ctx context.Context, key string) error {
	body, _ := json.Marshal(map[string]any{"path": dropboxPath(key)})
	resp, err := o.reqBytes(ctx, http.MethodPost, DropboxAPI+"/2/files/delete_v2", body, "application/json")
	if err != nil {
		return err
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if resp.StatusCode == http.StatusConflict && strings.Contains(string(msg), "not_found") {
		return nil
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("dropbox delete: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (o *oauthBackend) dropboxStat(ctx context.Context, key string) (int64, error) {
	body, _ := json.Marshal(map[string]any{"path": dropboxPath(key)})
	resp, err := o.reqBytes(ctx, http.MethodPost, DropboxAPI+"/2/files/get_metadata", body, "application/json")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("dropbox stat: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var meta struct {
		Size int64 `json:"size"`
	}
	return meta.Size, json.NewDecoder(resp.Body).Decode(&meta)
}

// ---- pCloud ----
//
// Files live inside a dedicated "OpenPak Saves" folder created under folderid=0 via
// createfolderifnotexists, so both Full-access and App-folder pCloud apps keep OpenPak's
// encrypted blobs isolated from the player's root directory. Keys are encoded to flat
// collision-free filenames directly inside that folder; uploadfile streams arbitrary sizes
// with nopartial=1.

const pcloudFolderName = "OpenPak Saves"

func pcloudFilename(key string) string {
	return strings.NewReplacer("_", "_u", "/", "_s").Replace(strings.TrimLeft(key, "/"))
}

func pcloudPath(key string) string {
	return "/" + pcloudFolderName + "/" + pcloudFilename(key)
}

func (o *oauthBackend) pcloudBase() string {
	return pcloudBaseURL(o.cfg.Location)
}

func (o *oauthBackend) pcloudFolder(ctx context.Context) (string, error) {
	o.mu.Lock()
	id := o.folderID
	o.mu.Unlock()
	if id != "" {
		return id, nil
	}
	o.folderMu.Lock()
	defer o.folderMu.Unlock()

	o.mu.Lock()
	id = o.folderID
	o.mu.Unlock()
	if id != "" {
		return id, nil
	}

	q := url.Values{"folderid": {"0"}, "name": {pcloudFolderName}}
	resp, err := o.req(ctx, http.MethodGet, o.pcloudBase()+"/createfolderifnotexists?"+q.Encode(), nil, 0)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("pcloud createfolderifnotexists: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Result   int    `json:"result"`
		Error    string `json:"error"`
		Metadata struct {
			FolderID int64 `json:"folderid"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", fmt.Errorf("pcloud createfolderifnotexists: decode: %w", err)
	}
	if out.Result != 0 {
		return "", fmt.Errorf("pcloud createfolderifnotexists: %d %s", out.Result, out.Error)
	}
	if out.Metadata.FolderID <= 0 {
		return "", errors.New("pcloud createfolderifnotexists: missing folderid")
	}
	id = strconv.FormatInt(out.Metadata.FolderID, 10)
	o.mu.Lock()
	o.folderID = id
	o.mu.Unlock()
	return id, nil
}

func (o *oauthBackend) pcloudPut(ctx context.Context, key string, r io.Reader, _ int64) error {
	folderID, err := o.pcloudFolder(ctx)
	if err != nil {
		return err
	}
	access, err := o.token(ctx)
	if err != nil {
		return err
	}
	name := pcloudFilename(key)
	q := url.Values{"folderid": {folderID}, "nopartial": {"1"}, "filename": {name}}
	target := o.pcloudBase() + "/uploadfile?" + q.Encode()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, pr)
	if err != nil {
		_ = pr.Close()
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", contentType)

	go func() {
		part, perr := mw.CreateFormFile("file", name)
		if perr == nil {
			_, perr = io.Copy(part, r)
		}
		if perr == nil {
			perr = mw.Close()
		}
		_ = pw.CloseWithError(perr)
	}()

	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		_ = pr.CloseWithError(err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("pcloud upload: %s %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Result int    `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return fmt.Errorf("pcloud upload: decode: %w", err)
	}
	if out.Result != 0 {
		if out.Result == 2005 {
			o.invalidateFolder(folderID)
		}
		return fmt.Errorf("pcloud upload: %d %s", out.Result, out.Error)
	}
	return nil
}

func (o *oauthBackend) pcloudGet(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	q := url.Values{"path": {pcloudPath(key)}}
	resp, err := o.req(ctx, http.MethodGet, o.pcloudBase()+"/getfilelink?"+q.Encode(), nil, 0)
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		Result int      `json:"result"`
		Error  string   `json:"error"`
		Hosts  []string `json:"hosts"`
		Path   string   `json:"path"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("pcloud getfilelink: %s", resp.Status)
	}
	if out.Result != 0 {
		return nil, 0, fmt.Errorf("pcloud getfilelink: %d %s", out.Result, out.Error)
	}
	if len(out.Hosts) == 0 || out.Path == "" {
		return nil, 0, errors.New("pcloud getfilelink: missing host or path")
	}
	dlURL, err := PCloudDownloadURL(out.Hosts[0], out.Path)
	if err != nil {
		return nil, 0, err
	}
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, 0, err
	}
	dlResp, err := oauthHTTPClient.Do(dlReq)
	if err != nil {
		return nil, 0, err
	}
	if dlResp.StatusCode != http.StatusOK {
		dlResp.Body.Close()
		return nil, 0, fmt.Errorf("pcloud download: %s", dlResp.Status)
	}
	return dlResp.Body, dlResp.ContentLength, nil
}

func (o *oauthBackend) pcloudDelete(ctx context.Context, key string) error {
	q := url.Values{"path": {pcloudPath(key)}}
	resp, err := o.req(ctx, http.MethodGet, o.pcloudBase()+"/deletefile?"+q.Encode(), nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("pcloud delete: %s", resp.Status)
	}
	var out struct {
		Result int    `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return fmt.Errorf("pcloud delete: decode: %w", err)
	}
	// 2005 = Directory does not exist, 2009 = File not found (already deleted).
	if out.Result != 0 && out.Result != 2005 && out.Result != 2009 {
		return fmt.Errorf("pcloud delete: %d %s", out.Result, out.Error)
	}
	return nil
}

func (o *oauthBackend) pcloudStat(ctx context.Context, key string) (int64, error) {
	q := url.Values{"path": {pcloudPath(key)}}
	resp, err := o.req(ctx, http.MethodGet, o.pcloudBase()+"/stat?"+q.Encode(), nil, 0)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("pcloud stat: %s", resp.Status)
	}
	var out struct {
		Result   int    `json:"result"`
		Error    string `json:"error"`
		Metadata struct {
			Size int64 `json:"size"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return 0, fmt.Errorf("pcloud stat: decode: %w", err)
	}
	if out.Result != 0 {
		return 0, fmt.Errorf("pcloud stat: %d %s", out.Result, out.Error)
	}
	return out.Metadata.Size, nil
}
