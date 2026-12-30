package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/localserver"
)

// Trust the OS-authenticated login terminal inherited at foreground start.
// A PTY attached to a managed session is never read by this loop.
func trustedConsole() bool {
	if os.Stdin.Fd() != 0 || os.Stdout.Fd() != 1 {
		return false
	}
	var in, out unix.Stat_t
	if unix.Fstat(0, &in) != nil || unix.Fstat(1, &out) != nil || in.Mode&unix.S_IFMT != unix.S_IFCHR ||
		in.Dev != out.Dev || in.Ino != out.Ino || int(in.Uid) != os.Geteuid() || in.Mode&0047 != 0 {
		return false
	}
	sid, e := unix.Getsid(0)
	ttySID, te := unix.IoctlGetInt(0, unix.TIOCGSID)
	fg, fe := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	attr, ae := unix.IoctlGetTermios(0, unix.TCGETS)
	return e == nil && te == nil && fe == nil && ae == nil && sid == ttySID && fg == unix.Getpgrp() && attr.Lflag&unix.ICANON != 0
}

func consoleLine(prompt string) (string, bool) {
	if !trustedConsole() || discardTerminalInput(0) != nil {
		return "", false
	}
	if _, err := fmt.Fprint(os.Stdout, prompt); err != nil {
		return "", false
	}
	line, ok := readReviewLine(bufio.NewReaderSize(os.Stdin, 512))
	return line, ok && trustedConsole()
}

// Reject the entire oversized answer, including any valid-looking suffix.
// A bad paste consumes the challenge but leaves the operator loop available.
func readReviewLine(input *bufio.Reader) (string, bool) {
	line, err := input.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		for err == bufio.ErrBufferFull {
			_, err = input.ReadSlice('\n')
		}
		return "", err == nil
	}
	if err != nil {
		return "", false
	}
	if len(line) >= 512 {
		return "", true
	}
	return string(line[:len(line)-1]), true
}

func reviewPrompt(r bridge.LocalReview, nonce string) string {
	header := fmt.Sprintf("\nVerified local Codex 0.174.0   daemon %d\nSession %+q  turn %+q  task %+q  prompt %+q\n", os.Getpid(), r.SessionID, r.TurnID, r.TaskID, r.PromptID)
	if r.Parameters == "" {
		return header + "Exact approval unavailable. Interrupt this whole turn only with cancel_turn " + nonce + "\n> "
	}
	var display struct{ Command, Cwd, Reason string }
	if json.Unmarshal([]byte(r.Parameters), &display) != nil {
		return ""
	}
	header += fmt.Sprintf("Command %+q\nWorking directory %+q\nReason %+q\nScope: one local command, no extra network or permission profile\n", display.Command, display.Cwd, display.Reason)
	return header + fmt.Sprintf("Request %s  provider RPC %s  revision %d\nDigest %s\nFull command execution parameters (quoted JSON, untrusted data)\n%+q\nOne execution only. No policy change. Reject sends %s.\nType approve_once %s or reject %s. Enter leaves pending.\n> ", r.RequestID, r.ProviderRequestID, r.Revision, r.Digest, r.Parameters, r.Reject, nonce, nonce)
}

func consoleDecision(line, nonce string, cancelOnly bool) string {
	for _, choice := range []string{"approve_once", "reject", "cancel_turn"} {
		if (choice == "cancel_turn") == cancelOnly && line == choice+" "+nonce {
			return choice
		}
	}
	return ""
}

func runReviewConsole(s *localserver.Server) {
	for {
		line, ok := consoleLine("\nLocal review: type review SESSION_ID (EOF closes console only)\n> ")
		if !ok {
			return
		}
		id, ok := strings.CutPrefix(line, "review ")
		if !ok || id == "" || strings.ContainsAny(id, " \t\r\n") {
			continue
		}
		r, err := s.LocalReview(id)
		if err != nil {
			fmt.Println("No verified pending turn available.")
			continue
		}
		nonce := rand.Text()[:10]
		expires := time.Now().Add(2 * time.Minute)
		prompt := reviewPrompt(r, nonce)
		if prompt == "" {
			continue
		}
		answer, ok := consoleLine(prompt)
		if !ok {
			return
		}
		choice := consoleDecision(answer, nonce, r.Parameters == "")
		if choice == "" || !time.Now().Before(expires) {
			fmt.Println("No decision sent.")
			continue
		}
		fmt.Println(s.ResolveLocal(r, choice))
	}
}
