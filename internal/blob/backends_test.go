package blob

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		if r.ContentLength != int64(len(body)) || len(r.TransferEncoding) != 0 {
			t.Errorf("multipart length %d, received %d, encoding %v", r.ContentLength, len(body), r.TransferEncoding)
		}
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
	for _, size := range []int64{10, 12} {
		if err := b.Put(ctx, key, strings.NewReader("hello drive"), size); err == nil {
			t.Fatalf("accepted incorrect size %d", size)
		}
		if files["file-1"] != nil {
			t.Fatal("uploaded invalid multipart body")
		}
	}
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

func TestOneDriveBackend(t *testing.T) {
	oldLimit, oldChunk := oneDriveSimpleLimit, oneDriveChunk
	oneDriveSimpleLimit = 32
	oneDriveChunk = 20
	defer func() { oneDriveSimpleLimit, oneDriveChunk = oldLimit, oldChunk }()

	var mu sync.Mutex
	files := map[string][]byte{}
	sessions := map[string]struct {
		key string
		buf []byte
	}{}
	rotated := ""

	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "od-at-1", "refresh_token": "od-rt-1", "expires_in": 3600})
		case "refresh_token":
			if r.Form.Get("refresh_token") != "od-rt-1" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "od-at-2", "refresh_token": "od-rt-2", "expires_in": 3600})
		}
	})
	mux.HandleFunc("GET /me", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"userPrincipalName": "player@outlook.com"})
	})
	mux.HandleFunc("/me/drive/special/approot:/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer od-at-2" {
			w.WriteHeader(401)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/me/drive/special/approot:/")
		switch {
		case strings.HasSuffix(rest, ":/content") && r.Method == http.MethodPut:
			key := strings.TrimSuffix(rest, ":/content")
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			files[key] = b
			mu.Unlock()
			w.WriteHeader(200)
		case strings.HasSuffix(rest, ":/createUploadSession") && r.Method == http.MethodPost:
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "missing application/json", 400)
				return
			}
			key := strings.TrimSuffix(rest, ":/createUploadSession")
			mu.Lock()
			sessions["s1"] = struct {
				key string
				buf []byte
			}{key: key}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"uploadUrl": "http://" + r.Host + "/od-session/s1"})
		case strings.HasSuffix(rest, ":/content") && r.Method == http.MethodGet:
			key := strings.TrimSuffix(rest, ":/content")
			mu.Lock()
			b, ok := files[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			_, _ = w.Write(b)
		case r.Method == http.MethodGet:
			mu.Lock()
			b, ok := files[rest]
			mu.Unlock()
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"size": len(b)})
		case r.Method == http.MethodDelete:
			mu.Lock()
			delete(files, rest)
			mu.Unlock()
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
	mux.HandleFunc("PUT /od-session/{sid}", func(w http.ResponseWriter, r *http.Request) {
		chunk, _ := io.ReadAll(r.Body)
		cr := r.Header.Get("Content-Range")
		slash := strings.LastIndexByte(cr, '/')
		total, _ := strconv.ParseInt(cr[slash+1:], 10, 64)
		mu.Lock()
		defer mu.Unlock()
		s := sessions[r.PathValue("sid")]
		s.buf = append(s.buf, chunk...)
		sessions[r.PathValue("sid")] = s
		if int64(len(s.buf)) >= total {
			files[s.key] = append([]byte(nil), s.buf...)
			w.WriteHeader(201)
			return
		}
		w.WriteHeader(202)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldTok, oldAPI := MicrosoftToken, GraphAPI
	MicrosoftToken, GraphAPI = srv.URL+"/token", srv.URL
	defer func() { MicrosoftToken, GraphAPI = oldTok, oldAPI }()

	p := Providers{MicrosoftClientID: "mid", MicrosoftClientSecret: "msec"}
	oc, err := p.Exchange(context.Background(), KindOneDrive, "code", "https://openpak.org/cb")
	if err != nil || oc.Account != "player@outlook.com" || oc.RefreshToken != "od-rt-1" {
		t.Fatalf("exchange: %+v %v", oc, err)
	}
	b, err := NewBackend(Config{Kind: KindOneDrive, OAuth: &oc}, p)
	if err != nil {
		t.Fatal(err)
	}
	b.(Rotator).OnRotate(func(next OAuthConfig) { rotated = next.RefreshToken })

	ctx := context.Background()
	if err := b.Put(ctx, "acct/small", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("small put: %v", err)
	}
	if rotated != "od-rt-2" {
		t.Fatalf("expected rotated refresh token od-rt-2, got %q", rotated)
	}
	big := testData(55)
	if err := b.Put(ctx, "acct/big", bytes.NewReader(big), int64(len(big))); err != nil {
		t.Fatalf("chunked put: %v", err)
	}
	if n, err := b.Stat(ctx, "acct/big"); err != nil || n != 55 {
		t.Fatalf("stat: %d %v", n, err)
	}
	rc, n, err := b.Get(ctx, "acct/big")
	if err != nil || n != 55 {
		t.Fatalf("get: %d %v", n, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, big) {
		t.Fatal("onedrive chunked readback mismatch")
	}
	if err := b.Delete(ctx, "acct/big"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, "acct/big"); err == nil {
		t.Fatal("deleted onedrive object still exists")
	}
}

func TestDropboxBackend(t *testing.T) {
	oldLimit, oldChunk := dropboxSimpleLimit, dropboxChunkSize
	dropboxSimpleLimit = 32
	dropboxChunkSize = 20
	defer func() { dropboxSimpleLimit, dropboxChunkSize = oldLimit, oldChunk }()

	var mu sync.Mutex
	files := map[string][]byte{}
	sessions := map[string][]byte{}
	var refreshCount atomic.Int32
	activeTok := "dbx-at-1"
	force401 := false

	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dbx-at-0", "refresh_token": "dbx-rt-1", "expires_in": 3600})
		case "refresh_token":
			n := refreshCount.Add(1)
			mu.Lock()
			activeTok = fmt.Sprintf("dbx-at-%d", n)
			tok := activeTok
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "expires_in": 3600})
		}
	})
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		tok := activeTok
		exp := force401
		if exp {
			force401 = false
		}
		mu.Unlock()
		if exp || r.Header.Get("Authorization") != "Bearer "+tok {
			w.WriteHeader(401)
			return false
		}
		return true
	}
	mux.HandleFunc("POST /2/users/get_current_account", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer dbx-at-0" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"email": "player@dropbox.test"})
	})
	mux.HandleFunc("POST /2/files/upload", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		files[arg.Path] = b
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"size": len(b)})
	})
	mux.HandleFunc("POST /2/files/upload_session/start", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sessions["ds1"] = b
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"session_id": "ds1"})
	})
	mux.HandleFunc("POST /2/files/upload_session/append_v2", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Cursor struct {
				SessionID string `json:"session_id"`
				Offset    int    `json:"offset"`
			} `json:"cursor"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if len(sessions[arg.Cursor.SessionID]) != arg.Cursor.Offset {
			w.WriteHeader(409)
			return
		}
		sessions[arg.Cursor.SessionID] = append(sessions[arg.Cursor.SessionID], b...)
		w.WriteHeader(200)
	})
	mux.HandleFunc("POST /2/files/upload_session/finish", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Cursor struct {
				SessionID string `json:"session_id"`
				Offset    int    `json:"offset"`
			} `json:"cursor"`
			Commit struct {
				Path string `json:"path"`
			} `json:"commit"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if len(sessions[arg.Cursor.SessionID]) != arg.Cursor.Offset {
			w.WriteHeader(409)
			return
		}
		files[arg.Commit.Path] = append(append([]byte(nil), sessions[arg.Cursor.SessionID]...), b...)
		delete(sessions, arg.Cursor.SessionID)
		_ = json.NewEncoder(w).Encode(map[string]any{"size": len(files[arg.Commit.Path])})
	})
	mux.HandleFunc("POST /2/files/download", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		mu.Lock()
		b, ok := files[arg.Path]
		mu.Unlock()
		if !ok {
			w.WriteHeader(409)
			return
		}
		w.Header().Set("Dropbox-API-Result", fmt.Sprintf(`{"size":%d}`, len(b)))
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /2/files/get_metadata", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&arg)
		mu.Lock()
		b, ok := files[arg.Path]
		mu.Unlock()
		if !ok {
			w.WriteHeader(409)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"size": len(b)})
	})
	mux.HandleFunc("POST /2/files/delete_v2", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&arg)
		mu.Lock()
		_, ok := files[arg.Path]
		delete(files, arg.Path)
		mu.Unlock()
		if !ok {
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"error_summary":"path_lookup/not_found/"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"path_lower": arg.Path}})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldTok, oldAPI, oldContent := DropboxTokenURL, DropboxAPI, DropboxContentAPI
	DropboxTokenURL, DropboxAPI, DropboxContentAPI = srv.URL+"/oauth2/token", srv.URL, srv.URL
	defer func() { DropboxTokenURL, DropboxAPI, DropboxContentAPI = oldTok, oldAPI, oldContent }()

	p := Providers{DropboxClientID: "did", DropboxClientSecret: "dsec"}
	if u, err := p.AuthURL(KindDropbox, "https://openpak.org/cb", "st"); err != nil || !strings.Contains(u, "token_access_type=offline") {
		t.Fatalf("auth url: %q %v", u, err)
	}
	oc, err := p.Exchange(context.Background(), KindDropbox, "code", "https://openpak.org/cb")
	if err != nil || oc.Account != "player@dropbox.test" || oc.RefreshToken != "dbx-rt-1" {
		t.Fatalf("exchange: %+v %v", oc, err)
	}
	cfg := Config{Kind: KindDropbox, OAuth: &oc}
	if _, err := Test(context.Background(), cfg, p); err != nil {
		t.Fatalf("dropbox test: %v", err)
	}
	b, err := NewBackend(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	big := testData(55)
	mu.Lock()
	force401 = true
	mu.Unlock()
	if err := b.Put(ctx, "acct/switch/big", &trickleReader{data: big, step: 13}, -1); err != nil {
		t.Fatalf("dropbox session put: %v", err)
	}
	if refreshCount.Load() < 2 {
		t.Fatalf("expected >=2 refreshes after 401, got %d", refreshCount.Load())
	}
	if n, err := b.Stat(ctx, "acct/switch/big"); err != nil || n != 55 {
		t.Fatalf("dropbox stat: %d %v", n, err)
	}
	rc, n, err := b.Get(ctx, "acct/switch/big")
	if err != nil || n != 55 {
		t.Fatalf("dropbox get: %d %v", n, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, big) {
		t.Fatal("dropbox readback mismatch")
	}
	if err := b.Delete(ctx, "acct/switch/big"); err != nil {
		t.Fatal(err)
	}
	// Second delete (not_found) is idempotent.
	if err := b.Delete(ctx, "acct/switch/big"); err != nil {
		t.Fatalf("idempotent delete failed: %v", err)
	}
}

func TestPCloudBackend(t *testing.T) {
	if _, err := defaultPCloudDownloadURL("evil.example", "/file"); err == nil {
		t.Fatal("defaultPCloudDownloadURL must reject non-pcloud hosts")
	}
	if u, err := defaultPCloudDownloadURL("c63.pcloud.com", "/abc/file"); err != nil || u != "https://c63.pcloud.com/abc/file" {
		t.Fatalf("defaultPCloudDownloadURL valid host: %q %v", u, err)
	}

	var mu sync.Mutex
	files := map[string][]byte{}
	folderID := int64(4242)
	folderCreates := 0
	folderMissing := false

	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "pcode" || r.Form.Get("client_id") != "pid" || r.Form.Get("client_secret") != "psec" {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2000, "error": "bad code"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "access_token": "pc-tok-eu", "locationid": 2})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "email": "player@pcloud.eu"})
	})
	mux.HandleFunc("GET /createfolderifnotexists", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Get("folderid") != "0" || r.URL.Query().Get("name") != pcloudFolderName {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		folderCreates++
		folderMissing = false
		id := folderID
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "metadata": map[string]any{"folderid": id, "path": "/" + pcloudFolderName}})
	})
	mux.HandleFunc("POST /uploadfile", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" || r.URL.Query().Get("nopartial") != "1" {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		wantFolder := strconv.FormatInt(folderID, 10)
		missing := folderMissing
		mu.Unlock()
		if r.URL.Query().Get("folderid") != wantFolder {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2005, "error": "Directory does not exist."})
			return
		}
		mr, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			w.WriteHeader(400)
			return
		}
		data, _ := io.ReadAll(part)
		if missing {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2005, "error": "Directory does not exist."})
			return
		}
		name := r.URL.Query().Get("filename")
		mu.Lock()
		files["/"+pcloudFolderName+"/"+name] = data
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0})
	})
	mux.HandleFunc("GET /stat", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" {
			w.WriteHeader(401)
			return
		}
		mu.Lock()
		b, ok := files[r.URL.Query().Get("path")]
		mu.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "metadata": map[string]any{"size": len(b)}})
	})
	mux.HandleFunc("GET /getfilelink", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" {
			w.WriteHeader(401)
			return
		}
		p := r.URL.Query().Get("path")
		mu.Lock()
		_, ok := files[p]
		mu.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0, "hosts": []string{"c1.pcloud.com"}, "path": "/dl/" + url.PathEscape(p)})
	})
	mux.HandleFunc("GET /dl/{encoded}", func(w http.ResponseWriter, r *http.Request) {
		p, err := url.PathUnescape(r.PathValue("encoded"))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		b, ok := files[p]
		mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /deletefile", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pc-tok-eu" {
			w.WriteHeader(401)
			return
		}
		p := r.URL.Query().Get("path")
		mu.Lock()
		missing := folderMissing
		_, ok := files[p]
		delete(files, p)
		mu.Unlock()
		if missing {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2005, "error": "Directory does not exist."})
			return
		}
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": 0})
	})

	euSrv := httptest.NewServer(mux)
	defer euSrv.Close()
	oldUS, oldEU, oldDL := PCloudUSAPI, PCloudEUAPI, PCloudDownloadURL
	PCloudUSAPI = "http://127.0.0.1:1" // must not be hit when locationid=2
	PCloudEUAPI = euSrv.URL
	PCloudDownloadURL = func(_, path string) (string, error) { return euSrv.URL + path, nil }
	defer func() { PCloudUSAPI, PCloudEUAPI, PCloudDownloadURL = oldUS, oldEU, oldDL }()

	p := Providers{PCloudClientID: "pid", PCloudClientSecret: "psec"}
	oc, err := p.ExchangeWithLocation(context.Background(), KindPCloud, "pcode", "https://openpak.org/cb", "2")
	if err != nil || oc.Account != "player@pcloud.eu" || oc.Location != "eu" || oc.RefreshToken != "pc-tok-eu" {
		t.Fatalf("pcloud exchange: %+v %v", oc, err)
	}
	cfg := Config{Kind: KindPCloud, OAuth: &oc}
	if _, err := Test(context.Background(), cfg, p); err != nil {
		t.Fatalf("pcloud test: %v", err)
	}
	b, err := NewBackend(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "acct/switch/0100_test/1/4096"
	payload := testData(123)
	if err := b.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("pcloud put: %v", err)
	}
	if err := b.Put(ctx, key+"-2", bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("pcloud second put: %v", err)
	}
	mu.Lock()
	createsAfterTwoPuts := folderCreates
	mu.Unlock()
	if createsAfterTwoPuts != 2 { // 1 from Test() backend + 1 cached for b
		t.Fatalf("expected cached folderid across puts, got %d createfolderifnotexists calls", createsAfterTwoPuts)
	}
	if n, err := b.Stat(ctx, key); err != nil || n != 123 {
		t.Fatalf("pcloud stat: %d %v", n, err)
	}
	rc, n, err := b.Get(ctx, key)
	if err != nil || n != 123 {
		t.Fatalf("pcloud get: %d %v", n, err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatal("pcloud readback mismatch")
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	// Second delete (result=2009) is idempotent.
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("pcloud idempotent delete: %v", err)
	}
	// Missing folder (result=2005) invalidates cached folderid and deletes idempotently; next put recreates folder.
	mu.Lock()
	folderMissing = true
	folderID = 4343
	mu.Unlock()
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("pcloud delete when folder missing: %v", err)
	}
	if err := b.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err == nil {
		t.Fatal("expected first put after folder deletion to fail with 2005")
	}
	if err := b.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("expected retry put after folder invalidation to recreate folder and succeed: %v", err)
	}
}

func TestNextcloudLoginFlowV2(t *testing.T) {
	// Private hosts must be refused before any network request when AllowPrivateStorage is false.
	if _, err := StartNextcloudLogin(context.Background(), "https://127.0.0.1"); err == nil {
		t.Fatal("private Nextcloud host must be refused")
	}

	allowLocal(t)
	var approved atomic.Bool
	dav := &webdav.Handler{
		Prefix:     "/remote.php/dav/files/alice",
		FileSystem: webdav.NewMemFS(),
		LockSystem: webdav.NewMemLS(),
	}
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /index.php/login/v2", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != nextcloudUserAgent {
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"poll": map[string]any{
				"token":    "nc-poll-tok",
				"endpoint": srvURL + "/index.php/login/v2/poll",
			},
			"login": srvURL + "/index.php/login/v2/flow/abc",
		})
	})
	mux.HandleFunc("POST /index.php/login/v2/poll", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("token") != "nc-poll-tok" {
			w.WriteHeader(400)
			return
		}
		if !approved.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"server":      srvURL,
			"loginName":   "alice",
			"appPassword": "minted-app-password",
		})
	})
	mux.HandleFunc("/remote.php/dav/files/alice/", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "alice" || p != "minted-app-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		dav.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	ctx := context.Background()
	flow, err := StartNextcloudLogin(ctx, srvURL)
	if err != nil || flow.PollToken != "nc-poll-tok" {
		t.Fatalf("start nextcloud: %+v %v", flow, err)
	}
	if _, ready, err := PollNextcloudLogin(ctx, flow.PollEndpoint, flow.PollToken); err != nil || ready {
		t.Fatalf("expected pending before approval, got ready=%v err=%v", ready, err)
	}
	approved.Store(true)
	wc, ready, err := PollNextcloudLogin(ctx, flow.PollEndpoint, flow.PollToken)
	if err != nil || !ready || wc == nil || wc.Username != "alice" || !strings.HasSuffix(wc.URL, "/remote.php/dav/files/alice/OpenPak") {
		t.Fatalf("approved poll: %+v ready=%v err=%v", wc, ready, err)
	}
	cfg := Config{Kind: KindNextcloud, WebDAV: wc}
	if _, err := Test(ctx, cfg, Providers{}); err != nil {
		t.Fatalf("nextcloud webdav test: %v", err)
	}
}
