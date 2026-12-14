package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// Register listeners on the main goroutine before waiting for termination.
type httpGroup struct {
	ctx     context.Context
	stop    context.CancelFunc
	servers []*http.Server
}

func newHTTPGroup() *httpGroup {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	return &httpGroup{ctx: ctx, stop: stop}
}

func (g *httpGroup) start(srv *http.Server, serve func() error) {
	g.servers = append(g.servers, srv)
	go func() {
		if err := serve(); err != http.ErrServerClosed {
			log.Fatalf("listener %s stopped: %v", srv.Addr, err)
		}
	}()
}
func (g *httpGroup) listen(srv *http.Server) {
	g.start(srv, srv.ListenAndServe)
}
func (g *httpGroup) wait() {
	<-g.ctx.Done()
	g.stop()
	drain(6*time.Second, g.servers...)
}

// Drain all listeners concurrently. Leave time for cleanup before the container
// runtime's ten-second kill deadline, even when a client keeps a stream open.
func drain(timeout time.Duration, servers ...*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		if srv == nil {
			continue
		}
		wg.Go(func() {
			if err := srv.Shutdown(ctx); err != nil {
				log.Printf("HTTP drain on %s: %v, closing connections", srv.Addr, err)
				_ = srv.Close()
			}
		})
	}
	wg.Wait()
}
