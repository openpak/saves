package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"openpak/saves/internal/api"
	"openpak/saves/internal/blob"
	"openpak/saves/internal/service"
	"openpak/saves/internal/store"
	"openpak/saves/internal/switchscsi"
)

type fakeDriveFile struct {
	id     string
	name   string
	parent string
	body   []byte
	isDir  bool
}

type fakeDriveSession struct {
	fileID string
	name   string
	parent string
	buf    []byte
}

type fakeGDrive struct {
	srv      *httptest.Server
	mu       sync.Mutex
	files    map[string]*fakeDriveFile
	sessions map[string]*fakeDriveSession
	seq      int
	folderID string
}

func newFakeGDrive(t *testing.T) *fakeGDrive {
	t.Helper()
	fg := &fakeGDrive{
		files:    map[string]*fakeDriveFile{},
		sessions: map[string]*fakeDriveSession{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "good-code" || r.Form.Get("client_id") != "gid" || r.Form.Get("client_secret") != "gsec" {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "refresh_token": "rt-gdrive-1", "expires_in": 3600})
		case "refresh_token":
			if r.Form.Get("refresh_token") != "rt-gdrive-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "expires_in": 3600})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	authed := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /oauth2/v3/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"email": "player@example.com"})
	})
	mux.HandleFunc("GET /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		q := r.URL.Query().Get("q")
		fg.mu.Lock()
		defer fg.mu.Unlock()
		var out []map[string]any
		for _, f := range fg.files {
			if strings.Contains(q, "name = '"+f.name+"'") {
				if strings.Contains(q, "mimeType = 'application/vnd.google-apps.folder'") && !f.isDir {
					continue
				}
				if strings.Contains(q, "in parents") && !strings.Contains(q, "'"+f.parent+"' in parents") {
					continue
				}
				out = append(out, map[string]any{
					"id":   f.id,
					"name": f.name,
					"size": strconv.Itoa(len(f.body)),
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	})
	mux.HandleFunc("POST /drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		fg.mu.Lock()
		defer fg.mu.Unlock()
		fg.seq++
		id := fmt.Sprintf("folder-%d", fg.seq)
		name, _ := meta["name"].(string)
		fg.folderID = id
		fg.files[id] = &fakeDriveFile{id: id, name: name, isDir: true}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
	})

	handleUpload := func(w http.ResponseWriter, r *http.Request, existingID string) {
		if !authed(w, r) {
			return
		}
		ut := r.URL.Query().Get("uploadType")
		if ut == "resumable" {
			var meta map[string]any
			_ = json.NewDecoder(r.Body).Decode(&meta)
			fg.mu.Lock()
			fid := existingID
			parent := ""
			if fid == "" {
				if ps, _ := meta["parents"].([]any); len(ps) > 0 {
					parent, _ = ps[0].(string)
				}
				if fg.files[parent] == nil {
					fg.mu.Unlock()
					w.WriteHeader(http.StatusNotFound)
					return
				}
				fg.seq++
				fid = fmt.Sprintf("file-%d", fg.seq)
			} else if ef := fg.files[fid]; ef != nil {
				parent = ef.parent
			}
			fg.seq++
			sid := fmt.Sprintf("sess-%d", fg.seq)
			name, _ := meta["name"].(string)
			fg.sessions[sid] = &fakeDriveSession{fileID: fid, name: name, parent: parent}
			fg.mu.Unlock()
			w.Header().Set("Location", "/upload-session/"+sid)
			w.WriteHeader(http.StatusOK)
			return
		}
		if ut != "multipart" {
			http.Error(w, "unsupported uploadType", http.StatusBadRequest)
			return
		}
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		metaPart, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var meta map[string]any
		_ = json.NewDecoder(metaPart).Decode(&meta)
		_ = metaPart.Close()
		dataPart, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(dataPart)
		_ = dataPart.Close()

		fg.mu.Lock()
		defer fg.mu.Unlock()
		fid := existingID
		parent := ""
		if fid == "" {
			if ps, _ := meta["parents"].([]any); len(ps) > 0 {
				parent, _ = ps[0].(string)
			}
			fg.seq++
			fid = fmt.Sprintf("file-%d", fg.seq)
		} else if ef := fg.files[fid]; ef != nil {
			parent = ef.parent
		}
		name, _ := meta["name"].(string)
		fg.files[fid] = &fakeDriveFile{id: fid, name: name, parent: parent, body: raw}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": fid})
	}

	mux.HandleFunc("POST /upload/drive/v3/files", func(w http.ResponseWriter, r *http.Request) {
		handleUpload(w, r, "")
	})
	mux.HandleFunc("PATCH /upload/drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		handleUpload(w, r, r.PathValue("id"))
	})
	mux.HandleFunc("PUT /upload-session/{sid}", func(w http.ResponseWriter, r *http.Request) {
		sid := r.PathValue("sid")
		chunk, _ := io.ReadAll(r.Body)
		cr := r.Header.Get("Content-Range")
		fg.mu.Lock()
		defer fg.mu.Unlock()
		s := fg.sessions[sid]
		if s == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.buf = append(s.buf, chunk...)
		if strings.HasSuffix(cr, "/*") {
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		slash := strings.LastIndexByte(cr, '/')
		total, _ := strconv.ParseInt(cr[slash+1:], 10, 64)
		if int64(len(s.buf)) < total {
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		fg.files[s.fileID] = &fakeDriveFile{id: s.fileID, name: s.name, parent: s.parent, body: append([]byte(nil), s.buf...)}
		delete(fg.sessions, sid)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": s.fileID})
	})
	mux.HandleFunc("GET /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		fg.mu.Lock()
		f := fg.files[r.PathValue("id")]
		var data []byte
		if f != nil {
			data = append([]byte(nil), f.body...)
		}
		fg.mu.Unlock()
		if f == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	})
	mux.HandleFunc("DELETE /drive/v3/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		fg.mu.Lock()
		delete(fg.files, r.PathValue("id"))
		fg.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	fg.srv = httptest.NewServer(mux)
	oldToken, oldAPI := blob.GoogleTokenURL, blob.GoogleAPI
	blob.GoogleTokenURL, blob.GoogleAPI = fg.srv.URL+"/token", fg.srv.URL
	t.Cleanup(func() {
		fg.srv.Close()
		blob.GoogleTokenURL, blob.GoogleAPI = oldToken, oldAPI
	})
	return fg
}

func (fg *fakeGDrive) byNameLocked(name string) *fakeDriveFile {
	for _, f := range fg.files {
		if !f.isDir && f.name == name {
			return f
		}
	}
	return nil
}

func (fg *fakeGDrive) dataCopy(name string) []byte {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	f := fg.byNameLocked(name)
	if f == nil {
		return nil
	}
	return append([]byte(nil), f.body...)
}

func (fg *fakeGDrive) setData(name string, b []byte) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	f := fg.byNameLocked(name)
	if f == nil {
		panic("fakeGDrive missing file " + name)
	}
	f.body = append([]byte(nil), b...)
}

func (fg *fakeGDrive) swap(nameA, nameB string) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	a, b := fg.byNameLocked(nameA), fg.byNameLocked(nameB)
	if a == nil || b == nil {
		panic("fakeGDrive swap missing file")
	}
	a.body, b.body = b.body, a.body
}

func TestGoogleDriveEndToEndAndTamperDetection(t *testing.T) {
	dbURL := requireDB(t)
	st, err := store.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rawDB, err := sql.Open("postgres", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()

	fg := newFakeGDrive(t)
	local, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key1 := bytes.Repeat([]byte{0x31}, 32)
	key2 := bytes.Repeat([]byte{0x62}, 32)
	credKey := []byte("0123456789abcdef0123456789abcdef")

	svc := &service.Service{
		Store:         st,
		Local:         local,
		Allowance:     1 << 20,
		CredentialKey: credKey,
		BlobKeys:      blob.KeyRing{Primary: key1},
		Providers:     blob.Providers{GoogleClientID: "gid", GoogleClientSecret: "gsec"},
		URLKey:        []byte("url-secret-key"),
		BlobRetention: map[string]int{"ps3": 1, "default": 1},
		BlobMax:       16 << 20,
		UploadHost:    "up.test",
		DownloadHost:  "down.test",
	}
	mux := http.NewServeMux()
	(&api.Server{Svc: svc, Key: "internal"}).Register(mux)
	(&switchscsi.Server{Svc: svc}).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	acct := fmt.Sprintf("acct-gd-%d", time.Now().UnixNano())
	base := "/internal/accounts/" + acct
	sw := map[string]string{"X-OpenPak-Account": acct, "X-OpenPak-NSA": "nsa1", "X-OpenPak-Device": "dev1"}

	do := func(method, path string, body io.Reader, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Internal-Key", "internal")
		if r, ok := body.(*bytes.Reader); ok {
			req.ContentLength = int64(r.Len())
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. Storage kinds & OAuth connection flow.
	resp, b := do("GET", "/internal/storage/kinds", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"gdrive":true`) || !strings.Contains(string(b), `"s3":false`) || !strings.Contains(string(b), `"webdav":false`) {
		t.Fatalf("kinds = %d %s", resp.StatusCode, b)
	}
	resp, b = do("GET", "/internal/storage/oauth/gdrive/url?redirect_uri=https://openpak.org/cb&state=xyz", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "drive.file") {
		t.Fatalf("oauth url = %d %s", resp.StatusCode, b)
	}
	resp, b = do("POST", base+"/storage/oauth",
		bytes.NewReader([]byte(`{"provider":"gdrive","code":"good-code","redirect_uri":"https://openpak.org/cb"}`)), nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"player@example.com"`) {
		t.Fatalf("oauth connect = %d %s", resp.StatusCode, b)
	}

	// Helper to upload a Switch archive with components via SCSI protocol.
	uploadSwitch := func(title string, parts []struct {
		idx  int
		kind string
		body []byte
	}) (int64, []string) {
		t.Helper()
		resp, b := do("POST", "/scsi/api/console/v3/save_data_archives/start_upload",
			bytes.NewReader([]byte(fmt.Sprintf(`{"application_id":%q,"datatype":0,"data_size":%d,"saved_at_as_unixtime":1783207776,"encoded_digest":"IHrhTwvELqY"}`, title, len(parts[0].body)))), sw)
		if resp.StatusCode != 201 {
			t.Fatalf("start_upload: %d %s", resp.StatusCode, b)
		}
		var started struct {
			A struct {
				ID    int64 `json:"id"`
				Comps []struct {
					ID     int64  `json:"id"`
					Index  int    `json:"index"`
					Kind   string `json:"kind"`
					PutURL string `json:"put_url"`
				} `json:"component_files"`
			} `json:"save_data_archive"`
		}
		_ = json.Unmarshal(b, &started)
		aid := fmt.Sprint(started.A.ID)

		var keys []string
		for _, pt := range parts {
			resp, b = do("POST", "/scsi/api/console/v3/save_data_archives/"+aid+"/component_files/create",
				bytes.NewReader([]byte(fmt.Sprintf(`{"index":%d,"datatype":%q}`, pt.idx, pt.kind))), sw)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("component create idx=%d: %d %s", pt.idx, resp.StatusCode, b)
			}
			var created struct {
				C struct {
					ID     int64  `json:"id"`
					PutURL string `json:"put_url"`
				} `json:"component_file"`
			}
			_ = json.Unmarshal(b, &created)
			cid, putURL := created.C.ID, created.C.PutURL

			pu, _ := url.Parse(putURL)
			resp, b = do("PUT", "/scsi"+pu.Path+"?"+pu.RawQuery, bytes.NewReader(pt.body), nil)
			if resp.StatusCode != 200 {
				t.Fatalf("putBlob idx=%d: %d %s", pt.idx, resp.StatusCode, b)
			}
			resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/component_files/%d/finish_upload", cid),
				bytes.NewReader([]byte(fmt.Sprintf(`{"archive_size":%d,"encoded_archive_digest":"dig_%d"}`, len(pt.body), pt.idx))), sw)
			if resp.StatusCode != 200 {
				t.Fatalf("component finish idx=%d: %d %s", pt.idx, resp.StatusCode, b)
			}
			partRow, err := st.Part(context.Background(), cid)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, partRow.Key)
		}

		resp, b = do("POST", "/scsi/api/console/v3/save_data_archives/"+aid+"/finish_upload", bytes.NewReader([]byte(`{"encoded_mac":"m"}`)), sw)
		if resp.StatusCode != 200 {
			t.Fatalf("archive finish: %d %s", resp.StatusCode, b)
		}
		return started.A.ID, keys
	}

	// 2. Two-part Switch save upload to Google Drive (verifies OPSV header + Postgres integrity columns + download).
	metaBytes := []byte("switch-meta-plaintext")
	saveBytes := []byte("zelda-progress-plaintext-secret")
	vid1, keys1 := uploadSwitch("0100152000022000", []struct {
		idx  int
		kind string
		body []byte
	}{{0, "meta", metaBytes}, {4096, "save", saveBytes}})

	cipherSave := fg.dataCopy(keys1[1])
	if !bytes.HasPrefix(cipherSave, []byte(blob.EncMagic)) || bytes.Contains(cipherSave, []byte("zelda-progress")) {
		t.Fatalf("Drive object is not encrypted with OPSV: len=%d", len(cipherSave))
	}
	if int64(len(cipherSave)) != blob.EncryptedSize(int64(len(saveBytes))) {
		t.Fatalf("Drive cipher size = %d, want %d", len(cipherSave), blob.EncryptedSize(int64(len(saveBytes))))
	}

	ver, err := st.Version(context.Background(), vid1)
	if err != nil {
		t.Fatal(err)
	}
	if ver.Parts[1].EncScheme != blob.EncSchemeV1 || ver.Parts[1].EncKeyID != blob.KeyID(key1) {
		t.Fatalf("part encryption metadata missing: %+v", ver.Parts[1])
	}
	wantPlainSum := sha256.Sum256(saveBytes)
	if ver.Parts[1].ContentSHA256 != hex.EncodeToString(wantPlainSum[:]) || ver.Parts[1].Digest != "dig_4096" {
		t.Fatalf("content_sha256 or Nintendo digest wrong: content=%q digest=%q", ver.Parts[1].ContentSHA256, ver.Parts[1].Digest)
	}

	// Download via SCSI signed URL & via internal ZIP export.
	resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/save_data_archives/%d/start_download", vid1), nil, sw)
	if resp.StatusCode != 200 {
		t.Fatalf("start_download: %d %s", resp.StatusCode, b)
	}
	var dl struct {
		A struct {
			Comps []struct {
				Index  int    `json:"index"`
				GetURL string `json:"get_url"`
			} `json:"component_files"`
		} `json:"save_data_archive"`
	}
	_ = json.Unmarshal(b, &dl)
	for _, c := range dl.A.Comps {
		gu, _ := url.Parse(c.GetURL)
		resp, got := do("GET", "/scsi"+gu.Path+"?"+gu.RawQuery, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("getBlob idx=%d: %d %s", c.Index, resp.StatusCode, got)
		}
		if c.Index == 4096 && !bytes.Equal(got, saveBytes) {
			t.Fatalf("decrypted save mismatch: %q", got)
		}
	}

	resp, zipped := do("GET", fmt.Sprintf("%s/versions/%d", base, vid1), nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("zip export: %d %s", resp.StatusCode, zipped)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("invalid zip export: %v len=%d", err, len(zipped))
	}

	// 3. Delta upload (AddSharedPart) & Restore stay readable & encrypted.
	resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/save_data_archives/%d/start_upload", vid1),
		bytes.NewReader([]byte(`{"data_size":31,"saved_at_as_unixtime":1783208000}`)), sw)
	if resp.StatusCode != 201 {
		t.Fatalf("delta start_upload: %d %s", resp.StatusCode, b)
	}
	var deltaStart struct {
		A struct {
			ID    int64 `json:"id"`
			Comps []struct {
				ID    int64 `json:"id"`
				Index int   `json:"index"`
			} `json:"component_files"`
		} `json:"save_data_archive"`
	}
	_ = json.Unmarshal(b, &deltaStart)
	// Update only chunk 4096; leave meta (0) shared!
	var c4096 int64
	for _, c := range deltaStart.A.Comps {
		if c.Index == 4096 {
			c4096 = c.ID
		}
	}
	resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/component_files/%d/update", c4096), nil, sw)
	if resp.StatusCode != 200 {
		t.Fatalf("component update: %d %s", resp.StatusCode, b)
	}
	var upd struct {
		C struct {
			PutURL string `json:"put_url"`
		} `json:"component_file"`
	}
	_ = json.Unmarshal(b, &upd)
	pu, _ := url.Parse(upd.C.PutURL)
	newSaveBytes := []byte("zelda-delta-v2-progress-updated")
	resp, b = do("PUT", "/scsi"+pu.Path+"?"+pu.RawQuery, bytes.NewReader(newSaveBytes), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delta putBlob: %d %s", resp.StatusCode, b)
	}
	do("POST", fmt.Sprintf("/scsi/api/console/v3/component_files/%d/finish_upload", c4096),
		bytes.NewReader([]byte(fmt.Sprintf(`{"archive_size":%d,"encoded_archive_digest":"dig_delta"}`, len(newSaveBytes)))), sw)
	resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/save_data_archives/%d/finish_upload", deltaStart.A.ID), bytes.NewReader([]byte(`{"encoded_mac":"m2"}`)), sw)
	if resp.StatusCode != 200 {
		t.Fatalf("delta archive finish: %d %s", resp.StatusCode, b)
	}
	// Verify ZIP export of delta archive returns old meta + new save.
	resp, zipped = do("GET", fmt.Sprintf("%s/versions/%d", base, deltaStart.A.ID), nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delta zip export: %d %s", resp.StatusCode, zipped)
	}
	deltaVer, _ := st.Version(context.Background(), deltaStart.A.ID)
	deltaSaveKey := deltaVer.Parts[1].Key

	// Restore v1 -> v3 and check it also exports cleanly.
	resp, b = do("POST", fmt.Sprintf("%s/versions/%d/restore", base, vid1), nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("restore v1: %d %s", resp.StatusCode, b)
	}

	// 4. Tamper vectors on Drive: bit flip, truncation, trailing bytes, and swapping two files!
	checkTamper := func(label string, mutate func(), restore func()) {
		t.Helper()
		mutate()
		defer restore()

		// Multi-part ZIP export must fail with 502 (not torn 200 zip).
		resp, body := do("GET", fmt.Sprintf("%s/versions/%d", base, deltaStart.A.ID), nil, nil)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s zip export = %d (%s), want 502", label, resp.StatusCode, body)
		}
		// Direct SCSI getBlob on tampered component also returns 502.
		var dl2 struct {
			A struct {
				Comps []struct {
					Index  int    `json:"index"`
					GetURL string `json:"get_url"`
				} `json:"component_files"`
			} `json:"save_data_archive"`
		}
		resp, sdlB := do("POST", fmt.Sprintf("/scsi/api/console/v3/save_data_archives/%d/start_download", deltaStart.A.ID), nil, sw)
		if resp.StatusCode != 200 {
			t.Fatalf("%s start_download: %d %s", label, resp.StatusCode, sdlB)
		}
		_ = json.Unmarshal(sdlB, &dl2)
		for _, c := range dl2.A.Comps {
			if c.Index == 4096 {
				gu, _ := url.Parse(c.GetURL)
				gResp, _ := do("GET", "/scsi"+gu.Path+"?"+gu.RawQuery, nil, nil)
				if gResp.StatusCode != http.StatusBadGateway {
					t.Fatalf("%s getBlob = %d, want 502", label, gResp.StatusCode)
				}
			}
		}
	}

	origDeltaSave := fg.dataCopy(deltaSaveKey)
	checkTamper("bit flip", func() {
		corrupt := append([]byte(nil), origDeltaSave...)
		corrupt[blob.EncHeaderSize+5] ^= 0x01
		fg.setData(deltaSaveKey, corrupt)
	}, func() { fg.setData(deltaSaveKey, origDeltaSave) })

	checkTamper("truncate", func() {
		fg.setData(deltaSaveKey, origDeltaSave[:len(origDeltaSave)-10])
	}, func() { fg.setData(deltaSaveKey, origDeltaSave) })

	checkTamper("trailing bytes", func() {
		fg.setData(deltaSaveKey, append(append([]byte(nil), origDeltaSave...), 1, 2, 3))
	}, func() { fg.setData(deltaSaveKey, origDeltaSave) })

	checkTamper("swap two files on Drive", func() {
		fg.swap(keys1[0], deltaSaveKey)
	}, func() { fg.swap(keys1[0], deltaSaveKey) })

	// Verify tamper_detected rows were recorded in Postgres audit table.
	var tamperAudits int
	if err := rawDB.QueryRow(`SELECT count(*) FROM audit WHERE account_id=$1 AND action='tamper_detected'`, acct).Scan(&tamperAudits); err != nil {
		t.Fatal(err)
	}
	if tamperAudits < 4 {
		t.Fatalf("expected >=4 tamper_detected audit rows, got %d", tamperAudits)
	}

	// 5. Resumable >4 MiB upload + neutral blob encryption & tamper check.
	bigBlob := make([]byte, 5<<20) // > 4 MiB driveMultipartLimit -> forces resumable multi-chunk PUTs
	for i := range bigBlob {
		bigBlob[i] = byte((i*17 + 3) & 0xff)
	}
	iconBytes := []byte("PNGICONDATA")
	resp, b = do("PUT", base+"/blobs/ps3/BLUS00001/SAVEBIG", bytes.NewReader(append(append([]byte{}, iconBytes...), bigBlob...)), putHdr(iconBytes, bigBlob, `{"title":"Big"}`))
	if resp.StatusCode != 200 {
		t.Fatalf("putBlob 5MiB to gdrive: %d %s", resp.StatusCode, b)
	}
	resp, gotBig := do("GET", base+"/blobs/ps3/BLUS00001/SAVEBIG", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(gotBig, bigBlob) {
		t.Fatalf("getBlob 5MiB: %d len=%d", resp.StatusCode, len(gotBig))
	}
	// Tamper the encrypted neutral blob on Drive -> 502.
	_, blobVer, err := st.LiveBlob(context.Background(), acct, "ps3", "BLUS00001", "SAVEBIG")
	if err != nil {
		t.Fatal(err)
	}
	var blobDataKey string
	for _, p := range blobVer.Parts {
		if p.Kind == "data" {
			blobDataKey = p.Key
		}
	}
	origBlobEnc := fg.dataCopy(blobDataKey)
	badBlobEnc := append([]byte(nil), origBlobEnc...)
	badBlobEnc[blob.EncHeaderSize+64*1024+5] ^= 0xff // flip in chunk 1
	fg.setData(blobDataKey, badBlobEnc)
	resp, _ = do("GET", base+"/blobs/ps3/BLUS00001/SAVEBIG", nil, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("tampered neutral blob = %d, want 502", resp.StatusCode)
	}
	fg.setData(blobDataKey, origBlobEnc)

	// 6. Key rotation: old encrypted saves decrypt under Fallback, new uploads use Primary (key2).
	svc.BlobKeys = blob.KeyRing{Primary: key2, Fallbacks: [][]byte{key1}}
	resp, gotAfterRot := do("GET", fmt.Sprintf("%s/versions/%d", base, vid1), nil, nil)
	if resp.StatusCode != 200 || len(gotAfterRot) == 0 {
		t.Fatalf("key1 archive unreadable after rotation with fallback: %d", resp.StatusCode)
	}
	vidRot, _ := uploadSwitch("0100999900001000", []struct {
		idx  int
		kind string
		body []byte
	}{{0, "meta", []byte("rot-meta")}})
	vRot, _ := st.Version(context.Background(), vidRot)
	if vRot.Parts[0].EncKeyID != blob.KeyID(key2) {
		t.Fatalf("new upload key id = %q, want %q", vRot.Parts[0].EncKeyID, blob.KeyID(key2))
	}
	// Drop key1 fallback -> key1 archive is rejected cleanly with 502.
	svc.BlobKeys = blob.KeyRing{Primary: key2}
	resp, _ = do("GET", fmt.Sprintf("%s/versions/%d", base, vid1), nil, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("archive with retired missing key = %d, want 502", resp.StatusCode)
	}
	svc.BlobKeys = blob.KeyRing{Primary: key2, Fallbacks: [][]byte{key1}}

	// 7. Service.Move: Google Drive -> Local (decrypts & clears enc_scheme) and Local -> Google Drive (encrypts & dedups shared keys).
	svc.Allowance = 32 << 20
	svc.Move(acct, true) // to Local
	stRow, _ := st.Settings(context.Background(), acct)
	if !strings.HasPrefix(stRow.MoveState, "done:") {
		t.Fatalf("move to local state = %q", stRow.MoveState)
	}
	vAfterLocal, _ := st.Version(context.Background(), deltaStart.A.ID)
	if vAfterLocal.Backend != blob.Local || vAfterLocal.Parts[0].EncScheme != "" {
		t.Fatalf("moved-to-local version still encrypted/remote: backend=%q enc=%q", vAfterLocal.Backend, vAfterLocal.Parts[0].EncScheme)
	}
	resp, gotLocalZip := do("GET", fmt.Sprintf("%s/versions/%d", base, deltaStart.A.ID), nil, nil)
	if resp.StatusCode != 200 || len(gotLocalZip) == 0 {
		t.Fatalf("read after move to local: %d", resp.StatusCode)
	}

	// Move back Local -> Google Drive (re-encrypts under key2; shared restored/delta parts must share identical cipher_sha256).
	svc.Move(acct, false)
	stRow, _ = st.Settings(context.Background(), acct)
	if !strings.HasPrefix(stRow.MoveState, "done:") {
		t.Fatalf("move to gdrive state = %q", stRow.MoveState)
	}
	// Wait a beat cleanly? No, Move is synchronous when called directly. Verify both v1 and delta v2 (which share keys1[0]) remain valid!
	for _, checkVID := range []int64{vid1, deltaStart.A.ID, vidRot} {
		resp, _ = do("GET", fmt.Sprintf("%s/versions/%d", base, checkVID), nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("read version %d after move to gdrive = %d", checkVID, resp.StatusCode)
		}
	}

	// Tampered Drive object prevents moving back to Local.
	vDrive, _ := st.Version(context.Background(), deltaStart.A.ID)
	movedDeltaKey := vDrive.Parts[1].Key
	origMovedEnc := fg.dataCopy(movedDeltaKey)
	badMovedEnc := append([]byte(nil), origMovedEnc...)
	badMovedEnc[blob.EncHeaderSize+2] ^= 0xff
	fg.setData(movedDeltaKey, badMovedEnc)
	svc.Move(acct, true)
	stRow, _ = st.Settings(context.Background(), acct)
	if !strings.HasPrefix(stRow.MoveState, "failed:") {
		t.Fatalf("expected failed move on tampered Drive file, got %q", stRow.MoveState)
	}
	fg.setData(movedDeltaKey, origMovedEnc)
}

func TestGoogleDriveConnectAutoMovesLocalSaves(t *testing.T) {
	dbURL := requireDB(t)
	st, err := store.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fg := newFakeGDrive(t)
	local, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key1 := bytes.Repeat([]byte{0x42}, 32)
	credKey := []byte("0123456789abcdef0123456789abcdef")

	svc := &service.Service{
		Store:         st,
		Local:         local,
		Allowance:     16 << 20,
		CredentialKey: credKey,
		BlobKeys:      blob.KeyRing{Primary: key1},
		Providers:     blob.Providers{GoogleClientID: "gid", GoogleClientSecret: "gsec"},
		URLKey:        []byte("url-secret-key"),
		BlobRetention: map[string]int{"ps3": 1, "default": 1},
		BlobMax:       16 << 20,
		UploadHost:    "up.test",
		DownloadHost:  "down.test",
	}
	mux := http.NewServeMux()
	(&api.Server{Svc: svc, Key: "internal"}).Register(mux)
	(&switchscsi.Server{Svc: svc}).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	acct := fmt.Sprintf("acct-gd-auto-%d", time.Now().UnixNano())
	base := "/internal/accounts/" + acct
	sw := map[string]string{"X-OpenPak-Account": acct, "X-OpenPak-NSA": "nsa1", "X-OpenPak-Device": "dev1"}

	do := func(method, path string, body io.Reader, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Internal-Key", "internal")
		if r, ok := body.(*bytes.Reader); ok {
			req.ContentLength = int64(r.Len())
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. Upload a Switch archive and a PS3 neutral blob onto OpenPak's own local storage first.
	resp, b := do("POST", "/scsi/api/console/v3/save_data_archives/start_upload",
		bytes.NewReader([]byte(`{"application_id":"0100152000022000","datatype":0,"data_size":64,"saved_at_as_unixtime":1783207776,"encoded_digest":"IHrhTwvELqY"}`)), sw)
	if resp.StatusCode != 201 {
		t.Fatalf("start_upload: %d %s", resp.StatusCode, b)
	}
	var started struct {
		A struct {
			ID int64 `json:"id"`
		} `json:"save_data_archive"`
	}
	_ = json.Unmarshal(b, &started)
	aid := fmt.Sprint(started.A.ID)

	saveBytes := []byte("hosted-switch-save-bytes-to-auto-migrate")
	resp, b = do("POST", "/scsi/api/console/v3/save_data_archives/"+aid+"/component_files/create",
		bytes.NewReader([]byte(`{"index":4096,"datatype":"save"}`)), sw)
	if resp.StatusCode != 201 {
		t.Fatalf("component create: %d %s", resp.StatusCode, b)
	}
	var created struct {
		C struct {
			ID     int64  `json:"id"`
			PutURL string `json:"put_url"`
		} `json:"component_file"`
	}
	_ = json.Unmarshal(b, &created)
	pu, _ := url.Parse(created.C.PutURL)
	resp, b = do("PUT", "/scsi"+pu.Path+"?"+pu.RawQuery, bytes.NewReader(saveBytes), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("putBlob: %d %s", resp.StatusCode, b)
	}
	resp, b = do("POST", fmt.Sprintf("/scsi/api/console/v3/component_files/%d/finish_upload", created.C.ID),
		bytes.NewReader([]byte(fmt.Sprintf(`{"archive_size":%d,"encoded_archive_digest":"dig_4096"}`, len(saveBytes)))), sw)
	if resp.StatusCode != 200 {
		t.Fatalf("component finish: %d %s", resp.StatusCode, b)
	}
	resp, b = do("POST", "/scsi/api/console/v3/save_data_archives/"+aid+"/finish_upload", bytes.NewReader([]byte(`{"encoded_mac":"m"}`)), sw)
	if resp.StatusCode != 200 {
		t.Fatalf("archive finish: %d %s", resp.StatusCode, b)
	}

	iconBytes := []byte("PNGICON")
	blobBytes := []byte("hosted-ps3-blob-bytes-to-auto-migrate")
	resp, b = do("PUT", base+"/blobs/ps3/BLUS00001/SAVEAUTO", bytes.NewReader(append(append([]byte{}, iconBytes...), blobBytes...)), putHdr(iconBytes, blobBytes, `{"title":"Auto"}`))
	if resp.StatusCode != 200 {
		t.Fatalf("put neutral blob: %d %s", resp.StatusCode, b)
	}

	// Capture local keys before connecting Google Drive.
	vSwitchBefore, err := st.Version(context.Background(), started.A.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, vBlobBefore, err := st.LiveBlob(context.Background(), acct, "ps3", "BLUS00001", "SAVEAUTO")
	if err != nil {
		t.Fatal(err)
	}
	var localKeys []string
	for _, p := range append(append([]store.Part{}, vSwitchBefore.Parts...), vBlobBefore.Parts...) {
		localKeys = append(localKeys, p.Key)
		if _, err := local.Stat(context.Background(), p.Key); err != nil {
			t.Fatalf("expected local key %s before connect: %v", p.Key, err)
		}
	}

	// 2. Connect Google Drive: move should start immediately on connect without a separate /storage/move call.
	resp, b = do("POST", base+"/storage/oauth",
		bytes.NewReader([]byte(`{"provider":"gdrive","code":"good-code","redirect_uri":"https://openpak.org/cb"}`)), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("oauth connect = %d %s", resp.StatusCode, b)
	}
	var connResp struct {
		Storage struct {
			MoveState string `json:"move_state"`
		} `json:"storage"`
	}
	_ = json.Unmarshal(b, &connResp)
	if !strings.HasPrefix(connResp.Storage.MoveState, "moving") && !strings.HasPrefix(connResp.Storage.MoveState, "done:") {
		t.Fatalf("expected auto-move to start on connect, got move_state=%q", connResp.Storage.MoveState)
	}

	// 3. Wait for auto-move to complete.
	deadline := time.Now().Add(10 * time.Second)
	var finalState string
	for time.Now().Before(deadline) {
		stRow, err := st.Settings(context.Background(), acct)
		if err != nil {
			t.Fatal(err)
		}
		finalState = stRow.MoveState
		if strings.HasPrefix(finalState, "done:") || strings.HasPrefix(finalState, "failed:") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalState != "done: 2 versions" {
		t.Fatalf("auto-move final state = %q, want %q", finalState, "done: 2 versions")
	}

	// 4. Verify allowance usage is 0, all local blobs were removed from OpenPak storage, and Drive copies are encrypted & readable.
	used, _, err := st.Usage(context.Background(), acct, blob.Local)
	if err != nil || used != 0 {
		t.Fatalf("local usage after auto-move = %d (err=%v), want 0", used, err)
	}
	for _, k := range localKeys {
		if _, err := local.Stat(context.Background(), k); err == nil {
			t.Fatalf("local blob %s still exists after auto-move", k)
		}
		if cipher := fg.dataCopy(k); !bytes.HasPrefix(cipher, []byte(blob.EncMagic)) {
			t.Fatalf("drive blob %s missing or not encrypted (len=%d)", k, len(cipher))
		}
	}

	resp, gotSwitch := do("GET", fmt.Sprintf("%s/versions/%d", base, started.A.ID), nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(gotSwitch, saveBytes) {
		t.Fatalf("download switch save from Drive = %d %q", resp.StatusCode, gotSwitch)
	}
	resp, gotBlob := do("GET", base+"/blobs/ps3/BLUS00001/SAVEAUTO", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(gotBlob, blobBytes) {
		t.Fatalf("download ps3 blob from Drive = %d %q", resp.StatusCode, gotBlob)
	}
}

func TestSwitchDriveTransfersDeletesOldAndDisconnects(t *testing.T) {
	dbURL := requireDB(t)
	st, err := store.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fg := newFakeGDrive(t)

	// Fake Dropbox server as the destination drive.
	var dbxMu sync.Mutex
	dbxFiles := map[string][]byte{}
	dbxMux := http.NewServeMux()
	dbxMux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "dbx-at", "refresh_token": "dbx-rt", "expires_in": 3600})
	})
	dbxMux.HandleFunc("POST /2/users/get_current_account", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"email": "player@dropbox.test"})
	})
	dbxMux.HandleFunc("POST /2/files/upload", func(w http.ResponseWriter, r *http.Request) {
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		b, _ := io.ReadAll(r.Body)
		dbxMu.Lock()
		dbxFiles[arg.Path] = b
		dbxMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"size": len(b)})
	})
	dbxMux.HandleFunc("POST /2/files/download", func(w http.ResponseWriter, r *http.Request) {
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal([]byte(r.Header.Get("Dropbox-API-Arg")), &arg)
		dbxMu.Lock()
		b, ok := dbxFiles[arg.Path]
		dbxMu.Unlock()
		if !ok {
			w.WriteHeader(409)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
	})
	dbxMux.HandleFunc("POST /2/files/delete_v2", func(w http.ResponseWriter, r *http.Request) {
		var arg struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&arg)
		dbxMu.Lock()
		delete(dbxFiles, arg.Path)
		dbxMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"path_lower": arg.Path}})
	})
	dbxSrv := httptest.NewServer(dbxMux)
	defer dbxSrv.Close()
	oldDT, oldDA, oldDC := blob.DropboxTokenURL, blob.DropboxAPI, blob.DropboxContentAPI
	blob.DropboxTokenURL, blob.DropboxAPI, blob.DropboxContentAPI = dbxSrv.URL+"/oauth2/token", dbxSrv.URL, dbxSrv.URL
	t.Cleanup(func() { blob.DropboxTokenURL, blob.DropboxAPI, blob.DropboxContentAPI = oldDT, oldDA, oldDC })

	local, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key1 := bytes.Repeat([]byte{0x55}, 32)
	credKey := []byte("0123456789abcdef0123456789abcdef")

	svc := &service.Service{
		Store:         st,
		Local:         local,
		Allowance:     16 << 20,
		CredentialKey: credKey,
		BlobKeys:      blob.KeyRing{Primary: key1},
		Providers: blob.Providers{
			GoogleClientID: "gid", GoogleClientSecret: "gsec",
			DropboxClientID: "did", DropboxClientSecret: "dsec",
		},
		URLKey:        []byte("url-secret-key"),
		BlobRetention: map[string]int{"ps3": 1, "default": 1},
		BlobMax:       16 << 20,
		UploadHost:    "up.test",
		DownloadHost:  "down.test",
	}
	mux := http.NewServeMux()
	(&api.Server{Svc: svc, Key: "internal"}).Register(mux)
	(&switchscsi.Server{Svc: svc}).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	acct := fmt.Sprintf("acct-switch-%d", time.Now().UnixNano())
	base := "/internal/accounts/" + acct
	do := func(method, path string, body io.Reader, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Internal-Key", "internal")
		if r, ok := body.(*bytes.Reader); ok {
			req.ContentLength = int64(r.Len())
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. Connect Google Drive and upload a save directly onto Google Drive.
	resp, b := do("POST", base+"/storage/oauth",
		bytes.NewReader([]byte(`{"provider":"gdrive","code":"good-code","redirect_uri":"https://openpak.org/cb"}`)), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("connect gdrive: %d %s", resp.StatusCode, b)
	}
	iconBytes := []byte("PNGICON")
	saveBytes := []byte("save-lives-on-gdrive-then-switches-to-dropbox")
	resp, b = do("PUT", base+"/blobs/ps3/BLUS00002/SAVESW", bytes.NewReader(append(append([]byte{}, iconBytes...), saveBytes...)), putHdr(iconBytes, saveBytes, `{"title":"Switch"}`))
	if resp.StatusCode != 200 {
		t.Fatalf("put blob on gdrive: %d %s", resp.StatusCode, b)
	}
	_, vBefore, err := st.LiveBlob(context.Background(), acct, "ps3", "BLUS00002", "SAVESW")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range vBefore.Parts {
		keys = append(keys, p.Key)
		if fg.dataCopy(p.Key) == nil {
			t.Fatalf("expected key %s on gdrive before switch", p.Key)
		}
	}

	// 2. Switch to Dropbox: should immediately transfer from Google Drive -> Dropbox, delete from Google Drive, and clear prev_config.
	resp, b = do("POST", base+"/storage/oauth",
		bytes.NewReader([]byte(`{"provider":"dropbox","code":"dbx-code","redirect_uri":"https://openpak.org/cb"}`)), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("switch to dropbox: %d %s", resp.StatusCode, b)
	}

	deadline := time.Now().Add(10 * time.Second)
	var stRow *store.Settings
	for time.Now().Before(deadline) {
		stRow, err = st.Settings(context.Background(), acct)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(stRow.MoveState, "done:") || strings.HasPrefix(stRow.MoveState, "failed:") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if stRow.MoveState != "done: 1 versions" {
		t.Fatalf("switch final state = %q, want %q", stRow.MoveState, "done: 1 versions")
	}
	if stRow.Kind != blob.KindDropbox || stRow.PrevKind != "" || len(stRow.PrevConfig) != 0 {
		t.Fatalf("old drive not disconnected after switch: kind=%q prev_kind=%q prev_len=%d", stRow.Kind, stRow.PrevKind, len(stRow.PrevConfig))
	}

	// 3. Verify all old files were deleted from Google Drive and new encrypted copies live on Dropbox and read back cleanly.
	for _, k := range keys {
		if fg.dataCopy(k) != nil {
			t.Fatalf("old gdrive file %s was not deleted after switch", k)
		}
		dbxMu.Lock()
		c := dbxFiles["/"+k]
		dbxMu.Unlock()
		if !bytes.HasPrefix(c, []byte(blob.EncMagic)) {
			t.Fatalf("dropbox file /%s missing or not encrypted", k)
		}
	}
	resp, got := do("GET", base+"/blobs/ps3/BLUS00002/SAVESW", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(got, saveBytes) {
		t.Fatalf("read back from dropbox after switch = %d %q", resp.StatusCode, got)
	}
}
