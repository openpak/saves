// Package api is the internal HTTP surface the website (and through it the emulators and
// the app) uses. Every route is behind X-Internal-Key; the caller has already decided who
// the account is. Ports.md: 20020.
//
//	GET    /internal/accounts/{account}/saves                                   every save with its live versions (console archives)
//	PUT|GET /internal/accounts/{account}/saves/{platform}/{title}               410 Gone: the emulator save API is retired
//	GET    /internal/accounts/{account}/versions/{id}                           one version's bytes
//	POST   /internal/accounts/{account}/versions/{id}/pin   {"pinned":true}
//	POST   /internal/accounts/{account}/versions/{id}/restore
//	DELETE /internal/accounts/{account}/versions/{id}
//	DELETE /internal/accounts/{account}/saves/{platform}/{title}              every backup of the title (200 {"deleted":n}; 404: none)
//	DELETE /internal/accounts/{account}/saves                                 account erasure: everything (200 {"titles","versions"}; 503: retry)
//	...blobs/...  neutral blobs for adapters (PS3 Online Storage): see blobs.go and docs/protocol.md
//	GET    /internal/accounts/{account}/storage                                 settings (no secret), usage, move state
//	PUT    /internal/accounts/{account}/storage      Config JSON (s3 | webdav)  test first, then save
//	GET    /internal/storage/kinds                   which kinds this deployment offers
//	GET    /internal/storage/oauth/{provider}/url?redirect_uri=&state=   the consent page
//	POST   /internal/accounts/{account}/storage/oauth {provider, code, redirect_uri}  finish a consent
//	DELETE /internal/accounts/{account}/storage
//	POST   /internal/accounts/{account}/storage/move[?to=allowance]   to the player's storage, or back
package api

import (
	"archive/zip"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"openpak/saves/internal/blob"
	"openpak/saves/internal/service"
	"openpak/saves/internal/store"
)

type Server struct {
	Svc *service.Service
	Key string
}

func (s *Server) Register(mux *http.ServeMux) {
	a := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, s.auth(h)) }
	a("GET /internal/accounts/{account}/saves", s.listSaves)
	a("PUT /internal/accounts/{account}/saves/{platform}/{title}", retired)
	a("GET /internal/accounts/{account}/saves/{platform}/{title}", retired)
	a("GET /internal/accounts/{account}/versions/{id}", s.getVersion)
	a("POST /internal/accounts/{account}/versions/{id}/pin", s.pin)
	a("POST /internal/accounts/{account}/versions/{id}/restore", s.restore)
	a("DELETE /internal/accounts/{account}/versions/{id}", s.deleteVersion)
	a("DELETE /internal/accounts/{account}/saves/{platform}/{title}", s.deleteTitle)
	a("DELETE /internal/accounts/{account}/saves", s.wipeAccount)
	a("GET /internal/accounts/{account}/storage", s.getStorage)
	a("PUT /internal/accounts/{account}/storage", s.putStorage)
	a("DELETE /internal/accounts/{account}/storage", s.deleteStorage)
	a("POST /internal/accounts/{account}/storage/move", s.move)
	a("GET /internal/storage/kinds", s.kinds)
	a("GET /internal/storage/oauth/{provider}/url", s.oauthURL)
	a("POST /internal/accounts/{account}/storage/oauth", s.oauthConnect)
	a("POST /internal/accounts/{account}/storage/nextcloud/start", s.nextcloudStart)
	a("POST /internal/accounts/{account}/storage/nextcloud/poll", s.nextcloudPoll)
	s.registerBlobs(a)
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Key == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Key")), []byte(s.Key)) != 1 {
			jsonErr(w, http.StatusUnauthorized, "internal key")
			return
		}
		h(w, r)
	}
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]any{"error": msg})
}

func failWith(w http.ResponseWriter, err error) {
	var q store.ErrQuota
	switch {
	case errors.As(err, &q):
		jsonOut(w, http.StatusInsufficientStorage, map[string]any{"error": "quota_exceeded", "used": q.Used, "limit": q.Limit, "wanted": q.Wanted})
	case errors.Is(err, store.ErrNotFound):
		jsonErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, blob.ErrTampered):
		jsonErr(w, http.StatusBadGateway, "save integrity verification failed: stored file was modified or corrupted")
	default:
		jsonErr(w, http.StatusBadGateway, err.Error())
	}
}

// VersionJSON is the wire shape of a version, shared with the website.
type VersionJSON struct {
	ID        int64      `json:"id"`
	Number    int        `json:"number"`
	Base      *int       `json:"base,omitempty"`
	Conflict  bool       `json:"conflict"`
	Pinned    bool       `json:"pinned"`
	Size      int64      `json:"size"`
	SHA256    string     `json:"sha256,omitempty"`
	Console   string     `json:"console"` // "Harbor" or "Switch"; never a device id
	Backend   string     `json:"backend"`
	Parts     int        `json:"parts"`
	SavedAt   *time.Time `json:"saved_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type SaveJSON struct {
	Platform string        `json:"platform"`
	TitleID  string        `json:"title_id"`
	Versions []VersionJSON `json:"versions"`
}

func versionJSON(v store.Version) VersionJSON {
	return VersionJSON{ID: v.ID, Number: v.Number, Base: v.BaseNumber, Conflict: v.Conflict, Pinned: v.Pinned, Size: v.Size,
		SHA256: v.SHA256, Console: ConsoleLabel(v.Meta), Backend: v.Backend, Parts: len(v.Parts), SavedAt: v.SavedAt, CreatedAt: v.CreatedAt}
}

// ConsoleLabel names the console a backup came from for a person: Harbor when the uploading
// client said so, otherwise Switch. Device ids and serials are never shown.
func ConsoleLabel(meta map[string]any) string {
	if o, _ := meta["origin"].(string); o == store.BlobOrigin {
		if l, _ := meta["label"].(string); l != "" {
			return l
		}
	}
	if c, _ := meta["client"].(string); c == "harbor" {
		return "Harbor"
	}
	return "Switch"
}

func (s *Server) listSaves(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	account := r.PathValue("account")
	saves, err := s.Svc.Store.Saves(ctx, account)
	if err != nil {
		failWith(w, err)
		return
	}
	out := []SaveJSON{}
	for _, sv := range saves {
		vs, err := s.Svc.Store.Versions(ctx, sv.ID, false)
		if err != nil {
			failWith(w, err)
			return
		}
		sj := SaveJSON{Platform: sv.Platform, TitleID: sv.TitleID, Versions: []VersionJSON{}}
		for _, v := range vs {
			sj.Versions = append(sj.Versions, versionJSON(v))
		}
		if len(sj.Versions) > 0 {
			out = append(out, sj)
		}
	}
	used, total, _ := s.Svc.Store.Usage(ctx, account, blob.Local)
	jsonOut(w, 200, map[string]any{"saves": out, "usage": map[string]any{"allowance_used": used, "allowance": s.Svc.Allowance, "total": total}})
}

// RetiredReason is what the retired emulator routes answer.
const RetiredReason = "emulator saves are retired; OpenPak's Save Data Cloud is console archives only"

// retired answers the emulator save routes, which no longer store or serve anything.
func retired(w http.ResponseWriter, _ *http.Request) {
	jsonErr(w, http.StatusGone, RetiredReason)
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) (*store.Version, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	v, err := s.Svc.Store.Version(r.Context(), id)
	if err == nil && v.Status == store.Retired {
		err = store.ErrNotFound // a retired emulator save is not there to anyone
	}
	if err != nil {
		failWith(w, err)
		return nil, false
	}
	// A version is reachable only through its own account.
	sv, err := s.Svc.Store.Saves(r.Context(), r.PathValue("account"))
	if err != nil {
		failWith(w, err)
		return nil, false
	}
	for _, x := range sv {
		if x.ID == v.SaveID {
			return v, true
		}
	}
	jsonErr(w, http.StatusNotFound, "not found")
	return nil, false
}

func (s *Server) getVersion(w http.ResponseWriter, r *http.Request) {
	v, ok := s.version(w, r)
	if !ok {
		return
	}
	s.stream(w, r, r.PathValue("account"), v)
}

// stream sends a version's bytes: an emulator save is one part and leaves as it arrived, a
// console backup is several and leaves as a zip.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, account string, v *store.Version) {
	if len(v.Parts) == 0 {
		jsonErr(w, http.StatusConflict, "this version has no content")
		return
	}
	if len(v.Parts) > 1 {
		s.streamZip(w, r, account, v)
		return
	}
	rc, size, err := s.Svc.OpenPart(r.Context(), account, v, v.Parts[0])
	if err != nil {
		failWith(w, err)
		return
	}
	defer rc.Close()
	w.Header().Set("X-Save-Version", strconv.Itoa(v.Number))
	w.Header().Set("X-Save-Sha256", v.SHA256)
	w.Header().Set("X-Save-Conflict", strconv.FormatBool(v.Conflict))
	w.Header().Set("Content-Type", "application/octet-stream")
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	_, _ = io.Copy(w, rc)
}

// streamZip opens and verifies every component before sending headers so any tampered or
// missing chunk fails cleanly with HTTP 502 instead of emitting a truncated zip.
func (s *Server) streamZip(w http.ResponseWriter, r *http.Request, account string, v *store.Version) {
	type openedPart struct {
		p  store.Part
		rc io.ReadCloser
	}
	opened := make([]openedPart, 0, len(v.Parts))
	defer func() {
		for _, o := range opened {
			_ = o.rc.Close()
		}
	}()
	for _, p := range v.Parts {
		rc, _, err := s.Svc.OpenPart(r.Context(), account, v, p)
		if err != nil {
			log.Printf("[saves] export version %d part %d: %v", v.ID, p.ID, err)
			failWith(w, err)
			return
		}
		opened = append(opened, openedPart{p: p, rc: rc})
	}
	w.Header().Set("X-Save-Version", strconv.Itoa(v.Number))
	w.Header().Set("X-Save-Sha256", v.SHA256)
	w.Header().Set("X-Save-Conflict", strconv.FormatBool(v.Conflict))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("save-v%d.zip", v.Number)))
	zw := zip.NewWriter(w)
	for _, o := range opened {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("%06d-%s.bin", o.p.Index, o.p.Kind), Method: zip.Store, Modified: v.CreatedAt})
		if err == nil {
			_, err = io.Copy(f, o.rc)
		}
		if err != nil {
			log.Printf("[saves] export version %d part %d: %v", v.ID, o.p.ID, err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		log.Printf("[saves] export version %d: %v", v.ID, err)
	}
}

func (s *Server) pin(w http.ResponseWriter, r *http.Request) {
	v, ok := s.version(w, r)
	if !ok {
		return
	}
	var in struct {
		Pinned bool `json:"pinned"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if err := s.Svc.Store.SetPinned(r.Context(), v.ID, in.Pinned); err != nil {
		failWith(w, err)
		return
	}
	jsonOut(w, 200, map[string]any{"pinned": in.Pinned})
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	v, ok := s.version(w, r)
	if !ok {
		return
	}
	// Restoring writes a new current version over the same bytes; the one it came from stays
	// exactly where it was.
	nv, gone, err := s.Svc.Store.Restore(r.Context(), v.ID)
	if err != nil {
		failWith(w, err)
		return
	}
	for _, g := range gone {
		s.Svc.DeleteBlobs(r.Context(), r.PathValue("account"), g)
	}
	s.Svc.Store.Audit(r.Context(), r.PathValue("account"), "restore", map[string]any{"from": v.ID, "version": nv.ID})
	jsonOut(w, 200, map[string]any{"restored": v.ID, "version": versionJSON(*nv)})
}

func (s *Server) deleteVersion(w http.ResponseWriter, r *http.Request) {
	v, ok := s.version(w, r)
	if !ok {
		return
	}
	gone, err := s.Svc.Store.MarkDeleted(r.Context(), v.ID)
	if err != nil {
		failWith(w, err)
		return
	}
	s.Svc.DeleteBlobs(r.Context(), r.PathValue("account"), *gone)
	s.Svc.Store.Audit(r.Context(), r.PathValue("account"), "delete", map[string]any{"version": v.ID})
	w.WriteHeader(http.StatusNoContent)
}

// deleteTitle removes every live backup of one title, pinned ones too: the caller (the
// account owner, after a confirmation) asked for all of them. The console's list simply no
// longer contains them.
func (s *Server) deleteTitle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	account := r.PathValue("account")
	sv, err := s.Svc.Store.SaveOf(ctx, account, r.PathValue("platform"), r.PathValue("title"))
	if err != nil {
		failWith(w, err)
		return
	}
	vs, err := s.Svc.Store.Versions(ctx, sv.ID, false)
	if err != nil {
		failWith(w, err)
		return
	}
	if len(vs) == 0 {
		jsonErr(w, http.StatusNotFound, "not found")
		return
	}
	for _, v := range vs {
		gone, err := s.Svc.Store.MarkDeleted(ctx, v.ID)
		if err != nil {
			failWith(w, err)
			return
		}
		s.Svc.DeleteBlobs(ctx, account, *gone)
	}
	s.Svc.Store.Audit(ctx, account, "delete_title", map[string]any{"title": sv.TitleID, "versions": len(vs)})
	jsonOut(w, 200, map[string]any{"deleted": len(vs)})
}

// wipeAccount irrevocably erases one account: every backup of every title
// (pinned, retired and tombstoned versions alike), the stored third-party
// storage credential, and the account's rows here, audit included. The
// account-erasure finaliser calls it once the deletion grace period is over,
// never a user flow: a deletion request alone must not destroy restorable data.
//
// Bytes on OpenPak's own storage must go: if any of them could not be deleted
// the call fails (503) and leaves the index in place, so a retry finds them
// again. Bytes on the player's own storage are deleted with the stored
// credential when that storage answers; when it does not, they are the
// player's, and the index and credential go anyway. A repeat is a no-op 200.
func (s *Server) wipeAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	account := r.PathValue("account")
	saves, err := s.Svc.Store.Saves(ctx, account)
	if err != nil {
		failWith(w, err)
		return
	}
	versions, kept := 0, 0
	for _, sv := range saves {
		vs, err := s.Svc.Store.Versions(ctx, sv.ID, true)
		if err != nil {
			failWith(w, err)
			return
		}
		for _, v := range vs {
			gone, err := s.Svc.Store.MarkDeleted(ctx, v.ID)
			if err != nil {
				failWith(w, err)
				return
			}
			s.Svc.DeleteBlobs(ctx, account, *gone)
			versions++
		}
		// DeleteBlobs forgets a version only once its bytes are gone.
		left, err := s.Svc.Store.Versions(ctx, sv.ID, true)
		if err != nil {
			failWith(w, err)
			return
		}
		for _, v := range left {
			if v.Backend == blob.Local {
				kept++
			}
		}
	}
	if kept > 0 {
		jsonErr(w, http.StatusServiceUnavailable, fmt.Sprintf("%d backups on OpenPak storage could not be deleted; retry", kept))
		return
	}
	if err := s.Svc.Store.WipeAccount(ctx, account); err != nil {
		failWith(w, err)
		return
	}
	log.Printf("[saves] account %s erased: %d titles, %d versions", account, len(saves), versions)
	jsonOut(w, 200, map[string]any{"titles": len(saves), "versions": versions})
}

// ---- storage settings ----

type storageJSON struct {
	Connected     bool       `json:"connected"`
	Kind          string     `json:"kind,omitempty"`
	Endpoint      string     `json:"endpoint,omitempty"`
	Region        string     `json:"region,omitempty"`
	Bucket        string     `json:"bucket,omitempty"`
	Prefix        string     `json:"prefix,omitempty"`
	AccessKey     string     `json:"access_key,omitempty"`
	PathStyle     bool       `json:"path_style,omitempty"`
	Insecure      bool       `json:"insecure,omitempty"`
	URL           string     `json:"url,omitempty"`            // webdav / nextcloud
	Username      string     `json:"username,omitempty"`       // webdav / nextcloud
	Account       string     `json:"account,omitempty"`        // oauth: the e-mail the provider reported
	SwitchingFrom string     `json:"switching_from,omitempty"` // previous drive kind still being drained
	LastTestAt    *time.Time `json:"last_test_at,omitempty"`
	LastTestOK    *bool      `json:"last_test_ok,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	MoveState     string     `json:"move_state,omitempty"`
	Usage         struct {
		AllowanceUsed int64 `json:"allowance_used"`
		Allowance     int64 `json:"allowance"`
		Total         int64 `json:"total"`
	} `json:"usage"`
}

func (s *Server) storageView(ctx context.Context, account string) (storageJSON, error) {
	var out storageJSON
	used, total, err := s.Svc.Store.Usage(ctx, account, blob.Local)
	if err != nil {
		return out, err
	}
	out.Usage.AllowanceUsed, out.Usage.Allowance, out.Usage.Total = used, s.Svc.Allowance, total
	st, err := s.Svc.Store.Settings(ctx, account)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Connected, out.Kind, out.SwitchingFrom = true, st.Kind, st.PrevKind
	out.LastTestAt, out.LastTestOK, out.LastError, out.MoveState = st.LastTestAt, st.LastTestOK, st.LastError, st.MoveState
	if cfg, err := blob.OpenConfig(s.Svc.CredentialKey, st.Config); err == nil {
		out.Kind = cfg.Kind
		switch {
		case cfg.S3 != nil:
			out.Endpoint, out.Region, out.Bucket, out.Prefix, out.AccessKey = cfg.S3.Endpoint, cfg.S3.Region, cfg.S3.Bucket, cfg.S3.Prefix, cfg.S3.AccessKey
			out.PathStyle, out.Insecure = cfg.S3.PathStyle, cfg.S3.Insecure
		case cfg.WebDAV != nil:
			out.URL, out.Username = cfg.WebDAV.URL, cfg.WebDAV.Username
		case cfg.OAuth != nil:
			out.Account = cfg.OAuth.Account
		}
	}
	return out, nil
}

func (s *Server) getStorage(w http.ResponseWriter, r *http.Request) {
	v, err := s.storageView(r.Context(), r.PathValue("account"))
	if err != nil {
		failWith(w, err)
		return
	}
	jsonOut(w, 200, v)
}

// putStorage tests the storage, then seals and stores it. A storage that fails the test is not
// stored: the player is told why and nothing changes. The body is an S3 or WebDAV Config; the
// OAuth kinds arrive through oauthConnect instead, because they start with a consent page.
func (s *Server) putStorage(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	var cfg blob.Config
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&cfg); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if cfg.Kind == "" {
		cfg.Kind = blob.KindS3
	}
	// Editing without re-entering the secret keeps the stored one.
	if st, err := s.Svc.Store.Settings(r.Context(), account); err == nil {
		if old, err := blob.OpenConfig(s.Svc.CredentialKey, st.Config); err == nil && old.Kind == cfg.Kind {
			if cfg.S3 != nil && old.S3 != nil && cfg.S3.SecretKey == "" && old.S3.AccessKey == cfg.S3.AccessKey {
				cfg.S3.SecretKey = old.S3.SecretKey
			}
			if cfg.WebDAV != nil && old.WebDAV != nil && cfg.WebDAV.Password == "" && old.WebDAV.Username == cfg.WebDAV.Username {
				cfg.WebDAV.Password = old.WebDAV.Password
			}
		}
	}
	s.storeTested(w, r, account, cfg)
}

// storeTested is the common tail of every connect: test, seal, store, report.
// An account has at most one active drive at a time. When switching from another drive that
// still holds live saves, the previous drive's credentials are kept temporarily until every
// save transfers over and is deleted from the old drive, then cleared automatically.
func (s *Server) storeTested(w http.ResponseWriter, r *http.Request, account string, cfg blob.Config) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if s.Svc.IsMoving(account) {
		jsonErr(w, http.StatusConflict, "a storage transfer is already running; wait for it to finish before switching drives")
		return
	}
	var prevKind string
	var prevConfig []byte
	if oldSt, err := s.Svc.Store.Settings(ctx, account); err == nil {
		if strings.HasPrefix(oldSt.MoveState, "moving") {
			jsonErr(w, http.StatusConflict, "a storage transfer is already running; wait for it to finish before switching drives")
			return
		}
		if oldCfg, oerr := blob.OpenConfig(s.Svc.CredentialKey, oldSt.Config); oerr == nil {
			sameDest := oldCfg.LocationID() == cfg.LocationID()
			if len(oldSt.PrevConfig) > 0 && !sameDest {
				jsonErr(w, http.StatusConflict, "finish transferring saves from your previous drive before switching to another drive")
				return
			}
			if sameDest {
				prevKind, prevConfig = oldSt.PrevKind, oldSt.PrevConfig
			} else {
				oldLoc := store.Location{Backend: oldCfg.Kind, ID: oldCfg.LocationID()}
				if n, cerr := s.Svc.Store.CountLiveAtLocation(ctx, account, oldLoc); cerr == nil && n > 0 {
					prevKind, prevConfig = oldCfg.Kind, oldSt.Config
				}
			}
		}
	}
	warning, err := blob.Test(ctx, cfg, s.Svc.Providers)
	if err != nil {
		jsonOut(w, http.StatusUnprocessableEntity, map[string]any{"error": "storage_test_failed", "detail": err.Error()})
		return
	}
	sealed, err := blob.SealConfig(s.Svc.CredentialKey, cfg)
	if err != nil {
		failWith(w, err)
		return
	}
	if err := s.Svc.Store.PutSettingsWithPrev(ctx, account, cfg.Kind, sealed, prevKind, prevConfig); err != nil {
		failWith(w, err)
		return
	}
	s.Svc.InvalidateBackend(account)
	_ = s.Svc.Store.SetTestResult(ctx, account, true, warning)
	s.Svc.Store.Audit(ctx, account, "storage_connect", cfg.Describe())
	// Immediately transfer any saves from the previous drive (and any OpenPak-hosted saves)
	// onto the new drive, deleting old copies once verified and disconnecting the old drive.
	if prevKind != "" {
		s.Svc.StartTransferToConnected(account)
	} else if vs, err := s.Svc.Store.LiveVersions(ctx, account, blob.Local); err == nil && len(vs) > 0 {
		s.Svc.StartMoveLocal(account)
	}
	v, _ := s.storageView(ctx, account)
	jsonOut(w, 200, map[string]any{"storage": v, "warning": warning})
}

// kinds says which storage kinds this deployment can connect, so a settings page offers only
// the buttons that will work.
func (s *Server) kinds(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, 200, s.Svc.Providers.Public())
}

// oauthURL is the consent page for a provider; the website redirects the player there.
func (s *Server) oauthURL(w http.ResponseWriter, r *http.Request) {
	u, err := s.Svc.Providers.AuthURL(r.PathValue("provider"), r.URL.Query().Get("redirect_uri"), r.URL.Query().Get("state"))
	if err != nil {
		jsonErr(w, http.StatusNotFound, err.Error())
		return
	}
	jsonOut(w, 200, map[string]any{"url": u})
}

// oauthConnect finishes a consent: exchanges the code, tests the drive, stores the refresh token.
func (s *Server) oauthConnect(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	var in struct {
		Provider    string `json:"provider"`
		Code        string `json:"code"`
		RedirectURI string `json:"redirect_uri"`
		Location    string `json:"location,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.Code == "" {
		jsonErr(w, http.StatusBadRequest, "provider, code and redirect_uri required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	oc, err := s.Svc.Providers.ExchangeWithLocation(ctx, in.Provider, in.Code, in.RedirectURI, in.Location)
	if err != nil {
		jsonOut(w, http.StatusUnprocessableEntity, map[string]any{"error": "storage_test_failed", "detail": err.Error()})
		return
	}
	s.storeTested(w, r, account, blob.Config{Kind: in.Provider, OAuth: &oc})
}

type nextcloudFlowState struct {
	Account  string `json:"account"`
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
	Expires  int64  `json:"exp"`
}

// nextcloudStart initiates Nextcloud Login Flow v2 for account and returns the browser login
// URL plus an encrypted flow token carrying the poll endpoint and poll secret.
func (s *Server) nextcloudStart(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	var in struct {
		Server string `json:"server"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || strings.TrimSpace(in.Server) == "" {
		jsonErr(w, http.StatusBadRequest, "Nextcloud server URL is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	flow, err := blob.StartNextcloudLogin(ctx, in.Server)
	if err != nil {
		jsonOut(w, http.StatusUnprocessableEntity, map[string]any{"error": "storage_test_failed", "detail": err.Error()})
		return
	}
	raw, _ := json.Marshal(nextcloudFlowState{
		Account:  account,
		Endpoint: flow.PollEndpoint,
		Token:    flow.PollToken,
		Expires:  time.Now().Add(20 * time.Minute).Unix(),
	})
	sealed, err := blob.SealBytes(s.Svc.CredentialKey, raw)
	if err != nil {
		failWith(w, err)
		return
	}
	jsonOut(w, http.StatusOK, map[string]any{
		"login_url":  flow.LoginURL,
		"flow_token": base64.RawURLEncoding.EncodeToString(sealed),
	})
}

// nextcloudPoll checks whether the player has approved the Nextcloud Login Flow v2 request.
// Answers 202 {"status":"pending"} while waiting, or tests, stores and auto-moves once ready.
func (s *Server) nextcloudPoll(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	var in struct {
		FlowToken string `json:"flow_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in); err != nil || in.FlowToken == "" {
		jsonErr(w, http.StatusBadRequest, "flow_token is required")
		return
	}
	sealed, err := base64.RawURLEncoding.DecodeString(in.FlowToken)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid flow_token")
		return
	}
	pt, err := blob.OpenBytes(s.Svc.CredentialKey, sealed)
	if err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid flow_token")
		return
	}
	var st nextcloudFlowState
	if err := json.Unmarshal(pt, &st); err != nil || st.Account != account || time.Now().Unix() > st.Expires {
		jsonErr(w, http.StatusBadRequest, "Nextcloud login session expired; start again")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cfg, ready, err := blob.PollNextcloudLogin(ctx, st.Endpoint, st.Token)
	if err != nil {
		jsonOut(w, http.StatusUnprocessableEntity, map[string]any{"error": "storage_test_failed", "detail": err.Error()})
		return
	}
	if !ready {
		jsonOut(w, http.StatusAccepted, map[string]any{"status": "pending"})
		return
	}
	s.storeTested(w, r, account, blob.Config{Kind: blob.KindNextcloud, WebDAV: cfg})
}

func (s *Server) deleteStorage(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	if err := s.Svc.Store.DeleteSettings(r.Context(), account); err != nil {
		failWith(w, err)
		return
	}
	s.Svc.InvalidateBackend(account)
	s.Svc.Store.Audit(r.Context(), account, "storage_disconnect", nil)
	w.WriteHeader(http.StatusNoContent)
}

// move sends an account's stored versions to its own storage, or with ?to=allowance brings
// them back to OpenPak's. Either way it runs in the background and can be run again.
func (s *Server) move(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	toAllowance := r.URL.Query().Get("to") == "allowance"
	st, err := s.Svc.Store.Settings(r.Context(), account)
	if err != nil && !toAllowance {
		jsonErr(w, http.StatusConflict, "no storage connected")
		return
	}
	if st != nil && strings.HasPrefix(st.MoveState, "moving") {
		jsonErr(w, http.StatusConflict, "a move is already running")
		return
	}
	if !s.Svc.StartMove(account, toAllowance, false) {
		jsonErr(w, http.StatusConflict, "a move is already running")
		return
	}
	jsonOut(w, http.StatusAccepted, map[string]any{"move_state": "moving"})
}

func copyBody(w http.ResponseWriter, r io.Reader) { _, _ = io.Copy(w, r) }
