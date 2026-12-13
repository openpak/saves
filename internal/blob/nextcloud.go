package blob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NextcloudFlow is the result of starting Nextcloud Login Flow v2 (POST /index.php/login/v2).
// The player opens LoginURL in their browser and grants access; PollNextcloudLogin polls
// PollEndpoint with PollToken until Nextcloud mints a dedicated app password.
type NextcloudFlow struct {
	LoginURL     string `json:"login_url"`
	PollEndpoint string `json:"poll_endpoint"`
	PollToken    string `json:"poll_token"`
}

const nextcloudUserAgent = "OpenPak Saves"

func nextcloudHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !AllowPrivateStorage && req.URL.Scheme != "https" {
				return errors.New("nextcloud redirect must use https")
			}
			return checkHost(req.URL.Hostname())
		},
	}
}

func parseNextcloudURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("Nextcloud server URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("invalid Nextcloud server URL")
	}
	if u.Scheme != "https" && !(AllowPrivateStorage && u.Scheme == "http") {
		return nil, errors.New("Nextcloud server URL must use https://")
	}
	if err := checkHost(u.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// StartNextcloudLogin initiates Nextcloud Login Flow v2 against the player's Nextcloud server.
func StartNextcloudLogin(ctx context.Context, rawServer string) (NextcloudFlow, error) {
	u, err := parseNextcloudURL(rawServer)
	if err != nil {
		return NextcloudFlow{}, err
	}
	base := strings.TrimRight(u.Scheme+"://"+u.Host+strings.TrimSuffix(u.Path, "/index.php/login/v2"), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/index.php/login/v2", nil)
	if err != nil {
		return NextcloudFlow{}, err
	}
	req.Header.Set("User-Agent", nextcloudUserAgent)
	resp, err := nextcloudHTTPClient().Do(req)
	if err != nil {
		return NextcloudFlow{}, fmt.Errorf("contact Nextcloud: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return NextcloudFlow{}, fmt.Errorf("Nextcloud login flow failed (%s): make sure this is a Nextcloud 16+ server", resp.Status)
	}
	var out struct {
		Poll struct {
			Token    string `json:"token"`
			Endpoint string `json:"endpoint"`
		} `json:"poll"`
		Login string `json:"login"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return NextcloudFlow{}, errors.New("unexpected response from Nextcloud login endpoint")
	}
	if out.Login == "" || out.Poll.Endpoint == "" || out.Poll.Token == "" {
		return NextcloudFlow{}, errors.New("incomplete response from Nextcloud login endpoint")
	}
	if _, err := parseNextcloudURL(out.Login); err != nil {
		return NextcloudFlow{}, fmt.Errorf("invalid Nextcloud login URL: %w", err)
	}
	if _, err := parseNextcloudURL(out.Poll.Endpoint); err != nil {
		return NextcloudFlow{}, fmt.Errorf("invalid Nextcloud poll endpoint: %w", err)
	}
	return NextcloudFlow{
		LoginURL:     out.Login,
		PollEndpoint: out.Poll.Endpoint,
		PollToken:    out.Poll.Token,
	}, nil
}

// PollNextcloudLogin checks whether the player has finished granting access in Nextcloud.
// When still waiting, ready is false and err is nil. When approved, it returns a WebDAVConfig
// pointed at <server>/remote.php/dav/files/<loginName>/OpenPak with the minted app password.
func PollNextcloudLogin(ctx context.Context, endpoint, token string) (cfg *WebDAVConfig, ready bool, err error) {
	if _, err := parseNextcloudURL(endpoint); err != nil {
		return nil, false, err
	}
	form := url.Values{"token": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", nextcloudUserAgent)
	resp, err := nextcloudHTTPClient().Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("poll Nextcloud: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("Nextcloud poll: %s", resp.Status)
	}
	var out struct {
		Server      string `json:"server"`
		LoginName   string `json:"loginName"`
		AppPassword string `json:"appPassword"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return nil, false, errors.New("unexpected response from Nextcloud poll endpoint")
	}
	if out.Server == "" || out.LoginName == "" || out.AppPassword == "" {
		return nil, false, errors.New("Nextcloud returned incomplete credentials")
	}
	if _, err := parseNextcloudURL(out.Server); err != nil {
		return nil, false, fmt.Errorf("invalid Nextcloud server URL: %w", err)
	}
	davURL := strings.TrimRight(out.Server, "/") + "/remote.php/dav/files/" + url.PathEscape(out.LoginName) + "/OpenPak"
	return &WebDAVConfig{
		URL:      davURL,
		Username: out.LoginName,
		Password: out.AppPassword,
	}, true, nil
}
