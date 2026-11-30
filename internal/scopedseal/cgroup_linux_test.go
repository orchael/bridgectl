//go:build linux

package scopedseal

import (
	"os"
	"testing"
)

func TestCgroupEventsParsing(t *testing.T) {
	for _, tc := range []struct {
		input     string
		populated bool
		valid     bool
	}{{"populated 0\nfrozen 0\n", false, true}, {"populated 1\n", true, true}, {"", false, false}, {"populated 0\npopulated 1\n", false, false}, {"populated 2\n", false, false}, {"populated\n", false, false}} {
		got, err := parsePopulated(tc.input)
		if (err == nil) != tc.valid || (err == nil && got != tc.populated) {
			t.Fatalf("%q: %v %v", tc.input, got, err)
		}
	}
}
func TestCgroupRequiresCgroupFilesystem(t *testing.T) {
	if c, err := openCgroup(t.TempDir()); err == nil {
		_ = c.close()
		t.Fatal("accepted non-cgroup filesystem")
	}
}
func TestDelegatedCgroupIntegration(t *testing.T) {
	if os.Getenv("BRIDGECTL_TEST_CGROUP_ROOT") == "" {
		t.Skip("requires a disposable delegated writable cgroup v2 hierarchy; host mount is read-only")
	}
	t.Skip("protected-identity launcher integration is not implemented; do not run unverified host operations")
}
