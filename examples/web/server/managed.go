package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/orchael/bridgectl/internal/webaccess"
)

func runManaged(port int) error {
	if _, err := os.Stat("ui/dist/index.html"); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", webaccess.Address(port))
	if err != nil {
		return err
	}
	defer listener.Close()

	// Holding the TCP port serializes ownership of this port's control socket.
	stateDir := localserver.StateDir()
	if err := webaccess.CheckDirectory(webaccess.Directory(stateDir, port)); err != nil {
		return err
	}
	path := webaccess.ControlAddress(stateDir, port)
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("control path %s is already in use", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	control, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer control.Close()

	password := rand.Text()
	app := newServer(0, "")
	app.localOnly = true
	server := &http.Server{
		Handler:           managedWebHandler(password, app),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	controlDone := make(chan struct{})
	go func() {
		defer close(controlDone)
		serveWebControl(control, password, server)
	}()
	if _, err := fmt.Println("ready"); err != nil {
		_ = server.Close()
		return err
	}
	err = <-done
	_ = control.Close()
	<-controlDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func managedWebHandler(password string, app http.Handler) http.Handler {
	protected := http.NewCrossOriginProtection().Handler(app)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		user, supplied, ok := r.BasicAuth()
		if !ok || user != "bridgectl" || subtle.ConstantTimeCompare([]byte(supplied), []byte(password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="bridgectl", charset="UTF-8"`)
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost || r.Method == http.MethodDelete {
			if r.Header.Get("X-Bridgectl-Web") != "1" {
				http.Error(w, "Missing browser request header", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		protected.ServeHTTP(w, r)
	})
}

func serveWebControl(control net.Listener, password string, server *http.Server) {
	for {
		conn, err := control.Accept()
		if err != nil {
			return
		}
		stop := handleWebControl(conn, password, control, server)
		_ = conn.Close()
		if stop {
			return
		}
	}
}

func handleWebControl(conn net.Conn, password string, control net.Listener, server *http.Server) bool {
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	action, err := bufio.NewReader(io.LimitReader(conn, 32)).ReadString('\n')
	if err != nil {
		return false
	}
	switch action {
	case "status\n":
		_, _ = fmt.Fprintln(conn, password)
	case "stop\n":
		_ = control.Close()
		_ = server.Close()
		_, _ = fmt.Fprintln(conn, "stopped")
		return true
	}
	return false
}
