package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestConsoleDecision(t *testing.T) {
	for _, bad := range []string{"", "yes", "approve_once", "approve_once abc ", "approve_once abc\nreject abc", "approve_once ABC", "approve_once \x1b", "cancel_turn abc", "acceptForSession abc"} {
		if consoleDecision(bad, "abc", false) != "" {
			t.Fatal("unsafe choice")
		}
	}
	if consoleDecision("approve_once abc", "abc", true) != "" || consoleDecision("reject abc", "abc", false) != "reject" || consoleDecision("cancel_turn abc", "abc", true) != "cancel_turn" {
		t.Fatal("wrong decision scope")
	}
	body := strings.Repeat("x", 8000) + "END"
	r := bridge.LocalReview{Parameters: fmt.Sprintf("{\"command\":\"\\u001b\\n%s\"}", body), RequestID: "request", Digest: "digest", Revision: 1}
	text := reviewPrompt(r, "abc")
	if strings.Contains(text, "\x1b") || !strings.Contains(text, body) || !strings.Contains(text, "approve_once abc") {
		t.Fatal("unsafe or truncated review")
	}
	if _, err := newServerStartCmd().Flags().GetBool("review-console"); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleRejectsPipe(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close(); _ = write.Close() }()
	original := os.Stdin
	os.Stdin = read
	defer func() { os.Stdin = original }()
	if trustedConsole() {
		t.Fatal("pipe accepted")
	}
}

func TestConsoleOverlongPaste(t *testing.T) {
	for _, n := range []int{511, 512, 2048} {
		reader := bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", n)+"\nreview next\n"), 512)
		if line, ok := readReviewLine(reader); !ok || line != "" {
			t.Fatal("invalid paste closed console")
		}
		if line, ok := readReviewLine(reader); !ok || line != "review next" {
			t.Fatal("failed to resume")
		}
		if _, ok := readReviewLine(reader); ok {
			t.Fatal("EOF accepted")
		}
	}
}
