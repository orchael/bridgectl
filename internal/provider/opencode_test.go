package provider

import (
	"slices"
	"testing"
)

func TestOpenCodeV2Defaults(t *testing.T) {
	p := NewOpenCodeProvider()
	if p.Binary() != "opencode" {
		t.Fatalf("binary = %q, want opencode", p.Binary())
	}
	if !slices.Equal(p.cfg.DefaultArgs, []string{"--standalone"}) {
		t.Fatalf("args = %q, want --standalone", p.cfg.DefaultArgs)
	}
	if len(p.cfg.RequiredEnv) != 0 {
		t.Fatalf("required env = %q, want no single-provider requirement", p.cfg.RequiredEnv)
	}
}
