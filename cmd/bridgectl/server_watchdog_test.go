package main

import (
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type blockedJournal struct {
	entered chan struct{}
	release chan struct{}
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
	socket := filepath.Join(t.TempDir(), "notify.sock")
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
	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	if err := sdNotify("WATCHDOG=1"); err == nil || !strings.Contains(err.Error(), "missing.sock") {
		t.Fatalf("sdNotify error = %v, want socket failure", err)
	}
}

func TestSDNotifyTimesOutWhenUnixgramReceiverIsFull(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd Unix datagram sockets are unavailable on Windows")
	}
	socket := filepath.Join(t.TempDir(), "notify.sock")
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
	for i := 0; i < 4096; i++ {
		started := time.Now()
		err := sdNotify(message)
		if err == nil {
			continue
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("blocked notification took %s: %v", elapsed, err)
		}
		return
	}
	t.Fatal("notification receiver did not fill within 4096 datagrams")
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
