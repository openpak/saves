package switchscsi

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openpak/saves/internal/service"
	"openpak/saves/internal/store"
)

func TestDigest32(t *testing.T) {
	full := base64.RawURLEncoding.EncodeToString(append([]byte{1, 2, 3, 4, 5, 6, 7, 8}, make([]byte, 24)...))
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{full, full, true},
		// An 8-byte commit id becomes the 32-byte form a 23.x console sends for it.
		{base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3, 4, 5, 6, 7, 8}), full, true},
		{"", "", false},
		{"!!not base64", "!!not base64", false},
		{base64.RawURLEncoding.EncodeToString(make([]byte, 33)), base64.RawURLEncoding.EncodeToString(make([]byte, 33)), false},
	} {
		got, ok := digest32(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("digest32(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestComplete(t *testing.T) {
	good := func() *archive {
		d, _ := digest32("AQIDBAUGBwg")
		return &archive{ID: 1, NsaID: "00000000000000aa", ApplicationID: "0100a00000bb0000", Status: "fixed", EncodedDigest: d}
	}
	if !complete(good()) {
		t.Fatal("a complete archive was refused")
	}
	for name, spoil := range map[string]func(*archive){
		"empty digest": func(a *archive) { a.EncodedDigest = "" },
		"bad status":   func(a *archive) { a.Status = "hand_over" },
		"no nsa":       func(a *archive) { a.NsaID = "" },
		"no title":     func(a *archive) { a.ApplicationID = "" },
	} {
		a := good()
		spoil(a)
		if complete(a) {
			t.Errorf("%s: an incomplete archive would reach the console", name)
		}
	}
}

func TestClientToken(t *testing.T) {
	for in, want := range map[string]string{"harbor/1.2 (linux)": "harbor", "  Harbor ": "harbor", "": "", "a b": "", "evil<script>": "", strings.Repeat("x", 40): ""} {
		if got := clientToken(in); got != want {
			t.Errorf("clientToken(%q) = %q, want %q", in, got, want)
		}
	}
}

type extendMockDriver struct {
	failExtend      error
	failSecondFetch error
	emptySecond     bool
	versionFetches  int
	extendCalls     int
}

func (d *extendMockDriver) Open(string) (driver.Conn, error) { return d, nil }
func (d *extendMockDriver) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused")
}
func (d *extendMockDriver) Close() error              { return nil }
func (d *extendMockDriver) Begin() (driver.Tx, error) { return nil, errors.New("unused") }

func (d *extendMockDriver) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "UPDATE versions SET timeout_at=") {
		d.extendCalls++
		if d.failExtend != nil {
			return nil, d.failExtend
		}
	}
	return driver.RowsAffected(1), nil
}

func (d *extendMockDriver) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	now := time.Now().UTC()
	switch {
	case strings.Contains(query, "FROM versions v WHERE v.id="):
		d.versionFetches++
		if d.versionFetches >= 2 {
			if d.failSecondFetch != nil {
				return nil, d.failSecondFetch
			}
			if d.emptySecond {
				return &mockRows{cols: []string{"id"}, empty: true}, nil
			}
		}
		return &mockRows{
			cols: []string{"id", "save_id", "number", "base_number", "status", "conflict", "pinned", "size", "sha256", "device", "backend", "location", "meta", "saved_at", "created_at", "finished_at", "timeout_at"},
			vals: []driver.Value{int64(99), int64(10), int64(1), nil, store.Uploading, false, false, int64(0), "", "dev", "gdrive", "", []byte(`{"origin":"console"}`), nil, now, nil, now.Add(time.Minute)},
		}, nil
	case strings.Contains(query, "FROM parts WHERE version_id="):
		return &mockRows{cols: []string{"id", "version_id", "idx", "kind", "status", "size", "digest", "content_sha256", "key", "enc_scheme", "enc_key_id", "cipher_size", "cipher_sha256", "shared"}, empty: true}, nil
	case strings.Contains(query, "FROM saves WHERE account_id"):
		return &mockRows{
			cols: []string{"id", "account_id", "platform", "title_id", "created_at"},
			vals: []driver.Value{int64(10), "acct-1", Platform, "0100000000000000", now},
		}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type mockRows struct {
	cols  []string
	vals  []driver.Value
	empty bool
	done  bool
}

func (r *mockRows) Columns() []string { return r.cols }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.empty || r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

func TestExtendUploadTimeoutHandlesStoreErrorsWithoutPanic(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failExtend      error
		failSecondFetch error
		emptySecond     bool
		wantStatus      int
		wantFetches     int
	}{
		{name: "extend canceled", failExtend: context.Canceled, wantStatus: http.StatusInternalServerError, wantFetches: 1},
		{name: "version refetch canceled", failSecondFetch: context.Canceled, wantStatus: http.StatusInternalServerError, wantFetches: 2},
		{name: "version disappeared", emptySecond: true, wantStatus: http.StatusNotFound, wantFetches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drv := &extendMockDriver{failExtend: tc.failExtend, failSecondFetch: tc.failSecondFetch, emptySecond: tc.emptySecond}
			drvName := fmt.Sprintf("scsi-extend-mock-%d", time.Now().UnixNano())
			sql.Register(drvName, drv)
			db, err := sql.Open(drvName, "")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			srv := &Server{Svc: &service.Service{Store: store.NewWithDB(db)}}
			req := httptest.NewRequest(http.MethodPost, "/scsi/api/console/v3/save_data_archives/99/extend_upload_timeout", nil)
			req.Header.Set("X-OpenPak-Account", "acct-1")
			req.Header.Set("X-OpenPak-NSA", "00000000000000aa")
			rec := httptest.NewRecorder()

			srv.storage(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if drv.extendCalls != 1 || drv.versionFetches != tc.wantFetches {
				t.Fatalf("extendCalls=%d versionFetches=%d, want 1 and %d", drv.extendCalls, drv.versionFetches, tc.wantFetches)
			}
		})
	}
}

func TestStageUpload(t *testing.T) {
	if _, err := stageUpload(strings.NewReader("abc"), 4); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	for _, size := range []int64{3, -1, stageLimit + 1} {
		in := strings.NewReader("abc")
		out, err := stageUpload(in, size)
		if err != nil || (out == in) != (size != 3) {
			t.Fatalf("size=%d err=%v", size, err)
		}
		data, err := io.ReadAll(out)
		if err != nil || string(data) != "abc" {
			t.Fatal(err)
		}
	}
}

func TestUploadIdleDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader := &uploadReader{body: r.Body, controller: http.NewResponseController(w), idle: 100 * time.Millisecond}
		if _, err := stageUpload(reader, 2); err == nil || reader.received != 1 {
			t.Errorf("received=%d err=%v", reader.received, err)
		}
		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, "PUT / HTTP/1.1\r\nHost: local\r\nContent-Length: 2\r\n\r\nx"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 408 {
		t.Fatal(resp.StatusCode)
	}
}
