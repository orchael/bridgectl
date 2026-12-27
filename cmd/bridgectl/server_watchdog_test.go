package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/localserver"
)

func shortNotifySocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bc-notify-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "sock")
}

type blockedJournal struct {
	entered chan struct{}
	release chan struct{}
}

type gatedJournal struct {
	entered chan struct{}
	release chan struct{}
	output  bytes.Buffer
}

func (j *gatedJournal) Write(p []byte) (int, error) {
	select {
	case j.entered <- struct{}{}:
	default:
	}
	<-j.release
	return j.output.Write(p)
}

func (j *blockedJournal) Write(p []byte) (int, error) {
	select {
	case j.entered <- struct{}{}:
	default:
	}
	<-j.release
	return len(p), nil
}

func TestSDNotifySendsToUnixgramSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd Unix datagram sockets are unavailable on Windows")
	}
	socket := shortNotifySocketPath(t)
	addr, err := net.ResolveUnixAddr("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	t.Setenv("NOTIFY_SOCKET", socket)
	if err := sdNotify("WATCHDOG=1"); err != nil {
		t.Fatalf("sdNotify: %v", err)
	}
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := listener.ReadFromUnix(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "WATCHDOG=1" {
		t.Fatalf("notification = %q", buf[:n])
	}
}

func TestSDNotifyReportsSocketFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd Unix datagram sockets are unavailable on Windows")
	}
	socket := shortNotifySocketPath(t)
	t.Setenv("NOTIFY_SOCKET", socket)
	if err := sdNotify("WATCHDOG=1"); err == nil || !strings.Contains(err.Error(), socket) {
		t.Fatalf("sdNotify error = %v, want socket failure", err)
	}
}

func TestSDNotifyTimesOutWhenUnixgramReceiverIsFull(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd Unix datagram sockets are unavailable on Windows")
	}
	socket := shortNotifySocketPath(t)
	addr, err := net.ResolveUnixAddr("unixgram", socket)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err := listener.SetReadBuffer(1024); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOTIFY_SOCKET", socket)
	// Never read from the receiver. The kernel's datagram queue must eventually
	// fill; the next notification must respect sdNotify's write deadline.
	message := strings.Repeat("x", 1024)
	sent := 0
	for i := 0; i < 4096; i++ {
		started := time.Now()
		err := sdNotify(message)
		if err == nil {
			sent++
			continue
		}
		var netErr net.Error
		if sent == 0 || !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("notification failed before receiver saturation or without a timeout: sent=%d error=%v", sent, err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("blocked notification took %s: %v", elapsed, err)
		}
		return
	}
	t.Fatal("notification receiver did not fill within 4096 datagrams")
}

func TestSDNotifyReadyRetriesAndStopsAfterFailure(t *testing.T) {
	attempts := 0
	sig, err := sdNotifyReady(func(state string) error {
		if state != "READY=1\nSTATUS=listening" {
			t.Fatalf("state = %q", state)
		}
		attempts++
		if attempts < 3 {
			return errors.New("socket full")
		}
		return nil
	}, make(chan os.Signal))
	if sig != nil || err != nil || attempts != 3 {
		t.Fatalf("readiness = (%v, %v), attempts = %d", sig, err, attempts)
	}
	attempts = 0
	_, err = sdNotifyReady(func(string) error {
		attempts++
		return errors.New("socket full")
	}, make(chan os.Signal))
	if err == nil || attempts != 3 {
		t.Fatalf("persistent readiness failure = %v, attempts = %d", err, attempts)
	}
}

func TestSDNotifyReadyStopsOnSignal(t *testing.T) {
	interrupt := make(chan os.Signal, 1)
	interrupt <- os.Interrupt
	sig, err := sdNotifyReady(func(string) error {
		t.Fatal("notification sent after shutdown signal")
		return nil
	}, interrupt)
	if err != nil || sig != os.Interrupt {
		t.Fatalf("interrupted readiness = (%v, %v)", sig, err)
	}
}

func TestWaitForServerSignalWhileAnnouncementBlocks(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	finished := make(chan os.Signal, 1)
	interrupt := make(chan os.Signal, 1)
	go func() {
		finished <- waitForServerSignal(interrupt, func() {
			close(entered)
			<-release
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("startup announcement never began")
	}
	interrupt <- os.Interrupt
	select {
	case sig := <-finished:
		if sig != os.Interrupt {
			t.Fatalf("shutdown signal = %v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked startup output delayed shutdown signal")
	}
}

func TestServerStopWithBlockedJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("isolated local server shutdown uses a Unix socket")
	}
	stateDir, err := os.MkdirTemp("/tmp", "bc-stop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	t.Setenv("HOME", stateDir)
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	journal := &blockedJournal{entered: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(journal.release)
	handler := newAsyncLogHandler(slog.NewTextHandler(journal, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger := slog.New(handler)
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	srv, err := localserver.Start(localserver.Config{
		StateDir: stateDir, ConfigPath: filepath.Join(stateDir, "bridge.yaml"),
		DBPath: filepath.Join(stateDir, "sessions.db"), Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("block journal")
	select {
	case <-journal.entered:
	case <-time.After(time.Second):
		t.Fatal("journal write was not blocked")
	}
	stopped := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("server shutdown blocked on the journal")
	}
	if handler.Flush(20 * time.Millisecond) {
		t.Fatal("blocked journal unexpectedly flushed")
	}
}

func TestAsyncLogHandlerFlush(t *testing.T) {
	var output bytes.Buffer
	handler := newAsyncLogHandler(slog.NewTextHandler(&output, nil))
	slog.New(handler).Info("shutdown complete")
	if !handler.Flush(time.Second) {
		t.Fatal("healthy journal did not flush")
	}
	if !strings.Contains(output.String(), "shutdown complete") {
		t.Fatalf("flushed log = %q", output.String())
	}
}

func TestAsyncLogHandlerReportsDroppedRecordsAfterJournalRecovers(t *testing.T) {
	journal := &gatedJournal{entered: make(chan struct{}, 1), release: make(chan struct{})}
	defer func() {
		select {
		case <-journal.release:
		default:
			close(journal.release)
		}
	}()
	handler := newAsyncLogHandler(slog.NewTextHandler(journal, nil))
	logger := slog.New(handler)
	logger.Info("first")
	select {
	case <-journal.entered:
	case <-time.After(time.Second):
		t.Fatal("journal write never blocked")
	}
	for i := 0; i < 300; i++ {
		logger.Info("queued", "index", i)
	}
	close(journal.release)
	if !handler.Flush(3 * time.Second) {
		t.Fatal("recovered journal did not flush")
	}
	if !strings.Contains(journal.output.String(), "log_records_dropped=") {
		t.Fatal("recovered journal did not report dropped records")
	}
}

func TestBoundedReadinessErrorOutput(t *testing.T) {
	if os.Getenv("BRIDGECTL_TEST_BLOCKED_ERROR") == "1" {
		journal := &blockedJournal{entered: make(chan struct{}, 1), release: make(chan struct{})}
		if writeErrorWithTimeout(journal, &readinessNotificationError{cause: errors.New("socket full")}, 20*time.Millisecond) {
			os.Exit(2)
		}
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBoundedReadinessErrorOutput$")
	cmd.Env = append(os.Environ(), "BRIDGECTL_TEST_BLOCKED_ERROR=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("blocked-output subprocess did not exit cleanly: %v, output=%q", err, output)
	}
}

func TestSDWatchdogKeepsSchedulingWhenJournalStalls(t *testing.T) {
	journal := &blockedJournal{entered: make(chan struct{}, 1), release: make(chan struct{})}
	logger := slog.New(slog.NewTextHandler(journal, nil))
	attempts := make(chan struct{}, 8)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		sdWatchdog(10*time.Millisecond, done, logger, func(string) error {
			select {
			case attempts <- struct{}{}:
			default:
			}
			return errors.New("notification failed")
		})
		close(finished)
	}()
	defer func() {
		close(done)
		close(journal.release)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("watchdog did not stop")
		}
	}()
	select {
	case <-journal.entered:
	case <-time.After(time.Second):
		t.Fatal("journal was never written")
	}
	for i := 0; i < 3; i++ {
		select {
		case <-attempts:
		case <-time.After(time.Second):
			t.Fatal("watchdog notification stopped while journal write was blocked")
		}
	}
}

func TestParseWatchdogResourceFields(t *testing.T) {
	fields := parseWatchdogResourceFields("MemAvailable:  2048 kB\nSwapFree: 0 kB\nMemTotal: 8192 kB\nVmRSS: bad kB\n", map[string]string{
		"MemAvailable": "available", "SwapFree": "swap_free", "VmRSS": "rss",
	})
	if len(fields) != 4 || fields[0] != "available" || fields[1] != uint64(2048) || fields[2] != "swap_free" || fields[3] != uint64(0) {
		t.Fatalf("resource fields = %v", fields)
	}
}
