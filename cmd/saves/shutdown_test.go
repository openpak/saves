package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDrainWaitsForActiveRequest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	result := make(chan int, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL)
		if err != nil {
			result <- 0
			return
		}
		resp.Body.Close()
		result <- resp.StatusCode
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("request did not start")
	}
	done := make(chan struct{})
	go func() { drain(2*time.Second, srv.Config); close(done) }()
	select {
	case <-done:
		close(release)
		t.Fatal("returned before request completed")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stalled")
	}
	if code := <-result; code != http.StatusNoContent {
		t.Fatalf("request interrupted: %d", code)
	}
}

func TestDrainClosesOverdueRequest(t *testing.T) {
	entered, closed := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(closed)
	}))
	defer srv.Close()
	go func() {
		if resp, err := srv.Client().Get(srv.URL); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	drain(50*time.Millisecond, srv.Config, nil)
	select {
	case <-closed:
	case <-time.After(time.Second):
		srv.CloseClientConnections()
		t.Fatal("overdue request remained connected")
	}
}
