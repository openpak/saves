package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/net/webdav"
)

// The WebDAV backend against a real WebDAV server (x/net's), through Test and the four verbs:
// parents are created on demand, sizes come back, and a wrong password is refused.
// allowLocal lets a test point a backend at its own httptest server; production refuses that
// destination on purpose (guard.go).
func allowLocal(t *testing.T) {
	t.Helper()
	AllowPrivateStorage = true
	t.Cleanup(func() { AllowPrivateStorage = false })
}

func TestWebDAVBackend(t *testing.T) {
	allowLocal(t)
	h := &webdav.Handler{FileSystem: webdav.NewMemFS(), LockSystem: webdav.NewMemLS()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "alice" || p != "app-pass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()
	cfg := Config{Kind: KindWebDAV, WebDAV: &WebDAVConfig{URL: srv.URL + "/saves", Username: "alice", Password: "app-pass"}}
	// The share's own folder does not exist yet, as a freshly named Nextcloud folder would not.
	if _, err := Test(ctx, cfg, Providers{}); err != nil {
		t.Fatalf("test: %v", err)
	}
	b, err := NewBackend(cfg, Providers{})
	if err != nil {
		t.Fatal(err)
	}
	key := "acct/citron/0100/7/0/7"
	if err := b.Put(ctx, key, strings.NewReader("hello dav"), 9); err != nil {
		t.Fatalf("put: %v", err)
	}
	if n, err := b.Stat(ctx, key); err != nil || n != 9 {
		t.Fatalf("stat: %d %v", n, err)
	}
	rc, n, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "hello dav" || n != 9 {
		t.Fatalf("get: %q %d", got, n)
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, key); err == nil {
		t.Fatal("deleted object still there")
	}
	bad := Config{Kind: KindWebDAV, WebDAV: &WebDAVConfig{URL: srv.URL + "/saves", Username: "alice", Password: "wrong"}}
	if _, err := Test(ctx, bad, Providers{}); err == nil {
		t.Fatal("wrong password passed the test")
	}
}

// The Google Drive backend against a stand-in for the token endpoint and the Drive API: the
// refresh token becomes an access token once, the app folder is created once and reused, a
// file is uploaded by name into it, read back, and deleted.
func TestGoogleDriveBackend(t *testing.T) {
	files := map[string]map[string]any{} // id -> {name, parents, body}
	refreshes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") != "rt-1" || r.Form.Get("client_secret") != "sec" {
			w.WriteHeader(401)
			return
		}
		refreshes++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "expires_in": 3600})
	})
	authed := func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer at-1" }
	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			w.WriteHeader(401)
			return
		}
		q := r.URL.Query().Get("q")
		var out []map[string]any
		for id, f := range files {
			name := f["name"].(string)
			if strings.Contains(q, "name = '"+name+"'") {
				if strings.Contains(q, "in parents") && !strings.Contains(q, "'"+f["parent"].(string)+"' in parents") {
					continue
				}
				out = append(out, map[string]any{"id": id, "name": name, "size": f["size"]})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	})
	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		files["folder-1"] = map[string]any{"name": meta["name"], "parent": "", "size": "0"}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "folder-1"})
	})
	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// The multipart carries metadata then bytes; pull the name and the last part crudely.
		s := string(body)
		name := s[strings.Index(s, `"name":"`)+8:]
		name = name[:strings.Index(name, `"`)]
		parts := strings.Split(s, "\r\n\r\n")
		data := strings.TrimSpace(strings.Split(parts[len(parts)-1], "\r\n--")[0])
		files["file-1"] = map[string]any{"name": name, "parent": "folder-1", "size": strconv.Itoa(len(data)), "body": data}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "file-1"})
	})
	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		f := files[r.PathValue("id")]
		if f == nil {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, f["body"].(string))
	})
	mux.HandleFunc("DELETE /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		delete(files, r.PathValue("id"))
		w.WriteHeader(204)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldToken, oldAPI := GoogleTokenURL, GoogleAPI
	GoogleTokenURL, GoogleAPI = srv.URL+"/token", srv.URL
	defer func() { GoogleTokenURL, GoogleAPI = oldToken, oldAPI }()

	p := Providers{GoogleClientID: "id", GoogleClientSecret: "sec"}
	cfg := Config{Kind: KindGoogle, OAuth: &OAuthConfig{Provider: KindGoogle, RefreshToken: "rt-1"}}
	b, err := NewBackend(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "acct/citron/0100/7/0/7"
	if err := b.Put(ctx, key, strings.NewReader("hello drive"), 11); err != nil {
		t.Fatalf("put: %v", err)
	}
	if files["folder-1"] == nil || files["folder-1"]["name"] != driveFolderName {
		t.Fatalf("app folder not created: %+v", files)
	}
	if n, err := b.Stat(ctx, key); err != nil || n != 11 {
		t.Fatalf("stat: %d %v", n, err)
	}
	rc, _, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "hello drive" {
		t.Fatalf("get: %q", got)
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if refreshes != 1 {
		t.Fatalf("refreshed %d times, want once", refreshes)
	}
	if _, err := p.AuthURL(KindGoogle, "https://openpak.org/cb", "st"); err != nil {
		t.Fatal(err)
	}
	if _, err := (Providers{}).AuthURL(KindOneDrive, "https://openpak.org/cb", "st"); err == nil {
		t.Fatal("an unconfigured provider must not produce a consent URL")
	}
}

func TestGoogleDriveResumableConcurrencyAndRecovery(t *testing.T) {
	oldLimit, oldChunk := driveMultipartLimit, driveChunkSize
	driveMultipartLimit = 64
	driveChunkSize = 32
	defer func() { driveMultipartLimit, driveChunkSize = oldLimit, oldChunk }()

	var mu sync.Mutex
	var folderCreates atomic.Int32
	var refreshCount atomic.Int32
	activeToken := "at-1"
	folderID := "folder-1"
	files := map[string]map[string]any{}
	sessions := map[string]struct {
		fileID string
		name   string
		parent string
		buf    []byte
		ranges []string
	}{}
	nextSeq := 0
	var seenRanges []string
	force404NextCreate := false
	force401Next := false

	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		n := refreshCount.Add(1)
		mu.Lock()
		activeToken = fmt.Sprintf("at-%d", n)
		tok := activeToken
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": 3600})
	})

	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		tok := activeToken
		expireOnce := force401Next
		if expireOnce {
			force401Next = false
		}
		mu.Unlock()
		if expireOnce || r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}

	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		q := r.URL.Query().Get("q")
		mu.Lock()
		defer mu.Unlock()
		var out []map[string]any
		for id, f := range files {
			if f["trashed"] == true {
				continue
			}
			name := f["name"].(string)
			if strings.Contains(q, "name = '"+name+"'") {
				if strings.Contains(q, "in parents") && !strings.Contains(q, "'"+f["parent"].(string)+"' in parents") {
					continue
				}
				out = append(out, map[string]any{"id": id, "name": name, "size": f["size"]})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	})

	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		n := folderCreates.Add(1)
		id := fmt.Sprintf("folder-%d", n)
		mu.Lock()
		folderID = id
		files[id] = map[string]any{"name": meta["name"], "parent": "", "size": "0"}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	})

	startSession := func(w http.ResponseWriter, r *http.Request, existingID string) {
		if !checkAuth(w, r) {
			return
		}
		if r.URL.Query().Get("uploadType") != "resumable" {
			http.Error(w, "expected resumable", http.StatusBadRequest)
			return
		}
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)

		mu.Lock()
		if existingID == "" && force404NextCreate {
			force404NextCreate = false
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fid := existingID
		parent := ""
		if fid == "" {
			parents, _ := meta["parents"].([]any)
			if len(parents) > 0 {
				parent, _ = parents[0].(string)
			}
			if files[parent] == nil {
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			nextSeq++
			fid = fmt.Sprintf("file-%d", nextSeq)
		} else if existing := files[fid]; existing != nil {
			parent, _ = existing["parent"].(string)
		}
		nextSeq++
		sid := fmt.Sprintf("sess-%d", nextSeq)
		name, _ := meta["name"].(string)
		sessions[sid] = struct {
			fileID string
			name   string
			parent string
			buf    []byte
			ranges []string
		}{fileID: fid, name: name, parent: parent}
		mu.Unlock()

		w.Header().Set("Location", "/upload-session/"+sid)
		w.WriteHeader(http.StatusOK)
	}

	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		startSession(w, r, "")
	})
	mux.HandleFunc("PATCH /upload/drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		startSession(w, r, r.PathValue("id"))
	})

	mux.HandleFunc("PUT /upload-session/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("sid")
		chunk, _ := io.ReadAll(r.Body)
		cr := r.Header.Get("Content-Range")
		mu.Lock()
		defer mu.Unlock()
		s, ok := sessions[sid]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.ranges = append(s.ranges, cr)
		seenRanges = append(seenRanges, cr)
		s.buf = append(s.buf, chunk...)
		sessions[sid] = s
		if strings.HasSuffix(cr, "/*") {
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		// Finalize if this reaches declared total (bytes a-b/total or bytes */0).
		slash := strings.LastIndexByte(cr, '/')
		total, _ := strconv.ParseInt(cr[slash+1:], 10, 64)
		if int64(len(s.buf)) < total {
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		files[s.fileID] = map[string]any{
			"name":   s.name,
			"parent": s.parent,
			"size":   strconv.Itoa(len(s.buf)),
			"body":   append([]byte(nil), s.buf...),
		}
		delete(sessions, sid)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": s.fileID})
	})

	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		mu.Lock()
		f := files[r.PathValue("id")]
		mu.Unlock()
		if f == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(f["body"].([]byte))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldToken, oldAPI := GoogleTokenURL, GoogleAPI
	GoogleTokenURL, GoogleAPI = srv.URL+"/token", srv.URL
	defer func() { GoogleTokenURL, GoogleAPI = oldToken, oldAPI }()

	b, err := NewBackend(Config{
		Kind:  KindGoogle,
		OAuth: &OAuthConfig{Provider: KindGoogle, RefreshToken: "rt-1"},
	}, Providers{GoogleClientID: "id", GoogleClientSecret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	ob := b.(*oauthBackend)
	ctx := context.Background()

	// Concurrent folder lookups/creation only create one "OpenPak saves" folder.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ferr := ob.driveFolder(ctx); ferr != nil {
				t.Errorf("concurrent driveFolder: %v", ferr)
			}
		}()
	}
	wg.Wait()
	if folderCreates.Load() != 1 {
		t.Fatalf("expected 1 folder create under concurrency, got %d", folderCreates.Load())
	}

	// Resumable upload > multipart limit with unknown total length (-1).
	payload := testData(70)
	key := "acct/switch/title/1/0/10"
	if err := b.Put(ctx, key, &trickleReader{data: payload, step: 19}, -1); err != nil {
		t.Fatalf("resumable unknown size put: %v", err)
	}
	wantRanges := []string{"bytes 0-31/*", "bytes 32-63/*", "bytes 64-69/70"}
	mu.Lock()
	gotRanges := append([]string(nil), seenRanges...)
	seenRanges = nil
	mu.Unlock()
	if strings.Join(gotRanges, ",") != strings.Join(wantRanges, ",") {
		t.Fatalf("resumable ranges = %v, want %v", gotRanges, wantRanges)
	}
	rc, _, err := b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatal("resumable unknown-size readback mismatch")
	}

	// Overwrite with exact multiple of chunk size (known length 64 -> >4 chunks of 16; wait driveChunkSize=32, limit=64, test 65 vs unknown exact 64).
	payload64 := testData(64)
	if err := b.Put(ctx, key, bytes.NewReader(payload64), -1); err != nil {
		t.Fatalf("resumable exact 2-chunk overwrite: %v", err)
	}
	rc, _, err = b.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload64) {
		t.Fatal("resumable exact-multiple overwrite mismatch")
	}

	// 401 refresh retry + 404 cached folder recovery on resumable create.
	mu.Lock()
	files[folderID]["trashed"] = true
	force401Next = true
	force404NextCreate = true
	mu.Unlock()
	key2 := "acct/switch/title/1/0/11"
	payload2 := testData(80)
	if err := b.Put(ctx, key2, bytes.NewReader(payload2), int64(len(payload2))); err != nil {
		t.Fatalf("resumable 401+404 recovery: %v", err)
	}
	if refreshCount.Load() < 2 {
		t.Fatalf("expected >= 2 token refreshes after 401, got %d", refreshCount.Load())
	}
	if folderCreates.Load() != 2 {
		t.Fatalf("expected folder recreate after cached 404, got %d", folderCreates.Load())
	}
}

// A location is the destination, not the credentials: rotating a key keeps a version readable,
// pointing at another bucket does not.
func TestLocationID(t *testing.T) {
	bucket := func(endpoint, name, prefix, key string) Config {
		return Config{Kind: KindS3, S3: &S3Config{Endpoint: endpoint, Bucket: name, Prefix: prefix, AccessKey: key, SecretKey: "s"}}
	}
	a := bucket("https://s3.example", "saves", "openpak", "AKIA1")
	if a.LocationID() != bucket("https://s3.example", "saves", "openpak", "AKIA2").LocationID() {
		t.Fatal("rotating the access key must not move the location")
	}
	for _, other := range []Config{
		bucket("https://s3.example", "saves-2", "openpak", "AKIA1"),
		bucket("https://other.example", "saves", "openpak", "AKIA1"),
		bucket("https://s3.example", "saves", "elsewhere", "AKIA1"),
		{Kind: KindWebDAV, WebDAV: &WebDAVConfig{URL: "https://cloud.example/dav"}},
		{Kind: KindGoogle, OAuth: &OAuthConfig{Provider: KindGoogle, Account: "a@example.com"}},
	} {
		if other.LocationID() == a.LocationID() {
			t.Fatalf("%s must be a different location", other.LocationID())
		}
	}
	g := Config{Kind: KindGoogle, OAuth: &OAuthConfig{Provider: KindGoogle, Account: "a@example.com"}}
	if g.LocationID() == (Config{Kind: KindGoogle, OAuth: &OAuthConfig{Provider: KindGoogle, Account: "b@example.com"}}).LocationID() {
		t.Fatal("two drives are two locations")
	}
}

// Storage on the deployment's own network is refused unless an administrator says otherwise.
func TestCheckHost(t *testing.T) {
	for _, bad := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.5", "192.168.1.10", "[::1]", "100.64.0.1"} {
		if err := checkEndpoint(bad + ":9000"); err == nil {
			t.Fatalf("%s must be refused", bad)
		}
	}
	if err := checkEndpoint("93.184.216.34:443"); err != nil {
		t.Fatalf("a public address must be allowed: %v", err)
	}
	AllowPrivateStorage = true
	defer func() { AllowPrivateStorage = false }()
	if err := checkEndpoint("127.0.0.1:9000"); err != nil {
		t.Fatalf("an administrator may allow a private target: %v", err)
	}
}
