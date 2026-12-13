package main

// Shutdown behaviour under a connected client.

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// TestShutdownCancelsInFlightRequests pins the BaseContext wiring. On the
// deployment host stainich logged "graceful shutdown: context deadline
// exceeded" whenever a client sat on an open Socket.IO long-poll or sync
// stream: the handler waited on a request context nothing ever cancelled, so
// Shutdown burned its whole 20s deadline. With BaseContext the process context
// cancels in-flight requests and Shutdown returns as soon as the handlers do.
func TestShutdownCancelsInFlightRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	released := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/socket.io/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done() // the long-poll waits here instead of answering
		close(released)
	})

	srv := newHTTPServer(ctx, "127.0.0.1:0", mux)
	listener, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()

	resp, err := http.Get("http://" + listener.Addr().String() + "/api/socket.io/?EIO=4&transport=polling")
	if err != nil {
		t.Fatalf("GET socket.io: %v", err)
	}
	defer resp.Body.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}

	cancel() // the signal handler cancel, which is what SIGTERM does
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown while a long-poll is still connected: %v", err)
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("handler still running after Shutdown; the request context was not cancelled")
	}
	select {
	case err := <-served:
		if err != nil && err != http.ErrServerClosed {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve never returned after Shutdown")
	}
}
