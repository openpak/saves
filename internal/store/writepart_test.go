package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedSQL struct {
	mu          sync.Mutex
	queries     []string
	postWriteSt string
	committed   bool
	rolledBack  bool
}

type mockDriver struct{ rec *recordedSQL }

func (d *mockDriver) Open(string) (driver.Conn, error) { return &mockConn{rec: d.rec}, nil }

type mockConn struct{ rec *recordedSQL }

func (c *mockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *mockConn) Close() error                        { return nil }
func (c *mockConn) Begin() (driver.Tx, error)           { return &mockTx{rec: c.rec}, nil }
func (c *mockConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &mockTx{rec: c.rec}, nil
}

func (c *mockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.rec.mu.Lock()
	c.rec.queries = append(c.rec.queries, query)
	c.rec.mu.Unlock()
	return driver.RowsAffected(1), nil
}

func (c *mockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.mu.Lock()
	c.rec.queries = append(c.rec.queries, query)
	postSt := c.rec.postWriteSt
	c.rec.mu.Unlock()

	switch {
	case strings.Contains(query, "SELECT s.account_id, v.backend, v.id FROM parts"):
		return &oneRow{cols: []string{"account_id", "backend", "id"}, vals: []driver.Value{"acct-1", "gdrive", int64(42)}}, nil
	case strings.Contains(query, "SELECT v.status, coalesce(p.size,0), p.shared FROM parts"):
		return &oneRow{cols: []string{"status", "size", "shared"}, vals: []driver.Value{Uploading, int64(0), false}}, nil
	case strings.Contains(query, "SELECT v.status, p.shared FROM parts"):
		st := Uploading
		if postSt != "" {
			st = postSt
		}
		return &oneRow{cols: []string{"status", "shared"}, vals: []driver.Value{st, false}}, nil
	case strings.Contains(query, "coalesce(sum("):
		return &oneRow{cols: []string{"sum"}, vals: []driver.Value{int64(0)}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type mockTx struct{ rec *recordedSQL }

func (t *mockTx) Commit() error {
	t.rec.mu.Lock()
	t.rec.committed = true
	t.rec.mu.Unlock()
	return nil
}

func (t *mockTx) Rollback() error {
	t.rec.mu.Lock()
	t.rec.rolledBack = true
	t.rec.mu.Unlock()
	return nil
}

type oneRow struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *oneRow) Columns() []string { return r.cols }
func (r *oneRow) Close() error      { return nil }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

func openMockStore(t *testing.T, rec *recordedSQL) *Store {
	t.Helper()
	name := fmt.Sprintf("writepart-mock-%d", time.Now().UnixNano())
	sql.Register(name, &mockDriver{rec: rec})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewWithDB(db)
}

func TestWritePartDefersRowLocksUntilAfterWrite(t *testing.T) {
	rec := &recordedSQL{}
	st := openMockStore(t, rec)

	var beforeWrite []string
	err := st.WritePart(context.Background(), 7, 1024, func(room int64) (PartWrite, error) {
		rec.mu.Lock()
		beforeWrite = append([]string(nil), rec.queries...)
		rec.mu.Unlock()
		if room != 1024 {
			t.Errorf("room = %d, want 1024", room)
		}
		return PartWrite{PlainSize: 128, Digest: "sha256:abc"}, nil
	})
	if err != nil {
		t.Fatalf("WritePart failed: %v", err)
	}
	for _, q := range beforeWrite {
		if strings.Contains(strings.ToUpper(q), "FOR UPDATE") {
			t.Fatalf("WritePart acquired row lock before write callback (blocks ExtendTimeout): %s", q)
		}
	}
	afterWrite := rec.queries[len(beforeWrite):]
	foundForUpdate := false
	for _, q := range afterWrite {
		if strings.Contains(q, "FOR UPDATE OF p, v") {
			foundForUpdate = true
			break
		}
	}
	if !foundForUpdate {
		t.Fatalf("expected post-write FOR UPDATE OF p, v re-check before commit, got %v", afterWrite)
	}
	if !rec.committed {
		t.Fatal("expected transaction commit")
	}
}

func TestWritePartRejectsMidUploadAbandon(t *testing.T) {
	rec := &recordedSQL{postWriteSt: Deleted}
	st := openMockStore(t, rec)

	err := st.WritePart(context.Background(), 7, 1024, func(int64) (PartWrite, error) {
		return PartWrite{PlainSize: 64, Digest: "sha256:abc"}, nil
	})
	if !errors.Is(err, ErrNotUploading) {
		t.Fatalf("err = %v, want ErrNotUploading", err)
	}
	if rec.committed || !rec.rolledBack {
		t.Fatalf("expected rollback on mid-upload abandon, committed=%v rolledBack=%v", rec.committed, rec.rolledBack)
	}
}

func TestWritePartDoesNotBlockExtendTimeoutOrRemoteStart(t *testing.T) {
	url := os.Getenv("SAVES_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SAVES_TEST_DATABASE_URL not set")
	}
	st, err := Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	sv, err := st.EnsureSave(ctx, fmt.Sprintf("lock-%d", time.Now().UnixNano()), "switch", "0100000000000000")
	if err != nil {
		t.Fatal(err)
	}
	defer st.db.ExecContext(ctx, `DELETE FROM saves WHERE id=$1`, sv.ID)
	v, err := st.NewVersion(ctx, sv.ID, nil, "dev", Location{Backend: "local"}, map[string]any{}, 0, nil, 5*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.AddPart(ctx, v.ID, 0, "meta", "lock-test")
	if err != nil {
		t.Fatal(err)
	}

	inWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		writeErr <- st.WritePart(ctx, p.ID, 0, func(int64) (PartWrite, error) {
			close(inWrite)
			<-releaseWrite
			return PartWrite{PlainSize: 16, Digest: "sha256:ok"}, nil
		})
	}()
	<-inWrite

	extCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := st.ExtendTimeout(extCtx, v.ID, 10*time.Minute); err != nil {
		close(releaseWrite)
		t.Fatalf("ExtendTimeout blocked during WritePart: %v", err)
	}
	next, startErr := st.NewVersion(extCtx, sv.ID, nil, "dev", Location{Backend: "gdrive"}, nil, 0, nil, time.Minute, 0)
	if startErr != nil || next.Number != v.Number+1 {
		close(releaseWrite)
		t.Fatalf("remote start during WritePart: version=%v error=%v", next, startErr)
	}
	close(releaseWrite)
	if err := <-writeErr; err != nil {
		t.Fatalf("WritePart failed: %v", err)
	}
}
