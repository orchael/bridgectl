package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/webaccess"
)

func TestManagedWebHandler(t *testing.T) {
	handler := managedWebHandler("test-password", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	tests := []struct {
		name      string
		method    string
		password  string
		header    bool
		fetchSite string
		want      int
	}{
		{"anonymous terminal stream", http.MethodGet, "", false, "", http.StatusUnauthorized},
		{"invalid password", http.MethodGet, "wrong", false, "", http.StatusUnauthorized},
		{"authenticated terminal stream", http.MethodGet, "test-password", false, "same-origin", http.StatusNoContent},
		{"form submission", http.MethodPost, "test-password", false, "", http.StatusForbidden},
		{"cross-origin input", http.MethodPost, "test-password", true, "cross-site", http.StatusForbidden},
		{"same-origin input", http.MethodPost, "test-password", true, "same-origin", http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "https://example.ts.net/api/sessions/id/input", nil)
			if tt.password != "" {
				req.SetBasicAuth("bridgectl", tt.password)
			}
			if tt.header {
				req.Header.Set("X-Bridgectl-Web", "1")
			}
			if tt.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tt.fetchSite)
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != tt.want {
				t.Fatalf("got status %d, want %d", resp.Code, tt.want)
			}
		})
	}
}

func TestManagedWebLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("managed web app requires Linux or macOS")
	}

	dir := t.TempDir()
	probe, err := net.Listen("unix", filepath.Join(dir, "probe.sock"))
	if errors.Is(err, os.ErrPermission) {
		t.Skip("execution environment disallows Unix sockets")
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()

	t.Chdir(dir)
	t.Setenv("BRIDGECTL_STATE_DIR", dir)
	if err := os.MkdirAll("ui/dist", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("ui/dist/index.html", []byte("browser app"), 0600); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp4", webaccess.Address(0))
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	if err := os.Mkdir(webaccess.Directory(dir, port), 0700); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- runManaged(port) }()
	control := webaccess.ControlAddress(dir, port)
	requestControl := func(action string) (string, error) {
		conn, err := net.DialTimeout("unix", control, time.Second)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if _, err := fmt.Fprintln(conn, action); err != nil {
			return "", err
		}
		reply, err := bufio.NewReader(conn).ReadString('\n')
		return strings.TrimSpace(reply), err
	}
	t.Cleanup(func() { _, _ = requestControl("stop") })

	var password string
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		password, err = requestControl("status")
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if password == "" {
		t.Fatalf("managed web app failed to report its password: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, "http://"+webaccess.Address(port), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("bridgectl", password)
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("browser request returned status %d", resp.StatusCode)
	}

	if reply, err := requestControl("stop"); err != nil || reply != "stopped" {
		t.Fatalf("stop reply %q, error %v", reply, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("managed web server did not stop")
	}
}
