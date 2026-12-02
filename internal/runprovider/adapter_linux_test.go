//go:build linux

package runprovider

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func relayFixture(t *testing.T, handler http.Handler) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relay.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	done := make(chan struct{})
	go func() { _ = server.Serve(listener); close(done) }()
	t.Cleanup(func() { _ = server.Close(); <-done })
	return path
}
func TestRelayForwardingAndPeerIsolation(t *testing.T) {
	path := relayFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Secret") != "" {
			t.Error("request or credential was forwarded incorrectly")
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != `{"model":"approved"}` {
			t.Errorf("body %q", raw)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: completed\n\n"))
	}))
	r, err := newRelay(context.Background(), path, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	req := httptest.NewRequest("POST", "http://run/v1/responses", strings.NewReader(`{"model":"approved"}`))
	req.Header.Set("Authorization", "Bearer should-not-forward")
	req.Header.Set("X-Secret", "do-not-forward")
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	if out.Code != 200 || out.Body.String() != "data: completed\n\n" {
		t.Fatalf("response: %d %q", out.Code, out.Body.String())
	}
	wrong, err := newRelay(context.Background(), path, uint32(os.Geteuid())+1)
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close()
	out = httptest.NewRecorder()
	wrong.ServeHTTP(out, httptest.NewRequest("POST", "http://run/v1/responses", strings.NewReader("{}")))
	if out.Code != 503 {
		t.Fatalf("wrong peer: %d", out.Code)
	}
	for _, target := range []string{"http://run/v1/responses?other=1", "http://run/other"} {
		out = httptest.NewRecorder()
		r.ServeHTTP(out, httptest.NewRequest("POST", target, strings.NewReader("{}")))
		if out.Code != 404 {
			t.Fatalf("unexpected path: %d", out.Code)
		}
	}
	out = httptest.NewRecorder()
	r.ServeHTTP(out, httptest.NewRequest("POST", "http://run/v1/responses", bytes.NewReader(make([]byte, maxRequest+1))))
	if out.Code != 400 {
		t.Fatalf("oversized request: %d", out.Code)
	}
}

func TestRelayStreamsBeforeUpstreamCloses(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	path := relayFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		<-release
		_, _ = w.Write([]byte("data: second\n\n"))
	}))
	relay, err := newRelay(context.Background(), path, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	server := httptest.NewServer(relay)
	defer server.Close()
	client := &http.Client{Timeout: 2 * time.Second}
	res, err := client.Post(server.URL+"/v1/responses", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("first event was not streamed: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	first := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "data: first\n\n" {
		t.Fatalf("first event: %q, %v", first, err)
	}
	unblock()
	remaining, err := io.ReadAll(res.Body)
	if err != nil || string(remaining) != "data: second\n\n" {
		t.Fatalf("remaining events: %q, %v", remaining, err)
	}
}
func TestRelayCancellationAndNoCredentialErrors(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{})
	path := relayFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		<-r.Context().Done()
		close(released)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	r, err := newRelay(ctx, path, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		out := httptest.NewRecorder()
		r.ServeHTTP(out, httptest.NewRequest("POST", "http://run/v1/responses", strings.NewReader("{}")))
		done <- out
	}()
	<-entered
	cancel()
	select {
	case out := <-done:
		if out.Code != 503 {
			t.Fatalf("cancel: %d", out.Code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not cancel")
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not cancelled")
	}
}
func TestRelayRejectsUnsafeSocket(t *testing.T) {
	path := relayFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := newRelay(context.Background(), path, uint32(os.Geteuid())); err == nil {
		t.Fatal("accepted unsafe socket")
	}
}

func TestAdapterCallbackLifetime(t *testing.T) {
	path := relayFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: ok\n\n"))
	}))
	ctx, cancel := context.WithCancel(context.Background())
	called := false
	err := runAdapter(ctx, path, uint32(os.Geteuid()), func(held context.Context, h http.Handler) error {
		called = true
		out := httptest.NewRecorder()
		h.ServeHTTP(out, httptest.NewRequest("POST", "http://run/v1/responses", strings.NewReader("{}")))
		if out.Code != 200 {
			t.Fatalf("adapter response: %d", out.Code)
		}
		cancel()
		<-held.Done()
		return nil
	})
	if !called || err == nil {
		t.Fatalf("cancelled adapter: called=%v err=%v", called, err)
	}
	if err := runAdapter(context.Background(), path, uint32(os.Geteuid()), nil); err == nil {
		t.Fatal("accepted missing work owner")
	}
}
