package localserver

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestServerAddressPublication(t *testing.T) {
	for _, old := range []string{"", "old.sock"} {
		t.Run("previous="+old, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "server.addr")
			if old != "" {
				if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			checkOld := func() {
				t.Helper()
				data, err := os.ReadFile(path)
				if old == "" && errors.Is(err, os.ErrNotExist) {
					return
				}
				if old == "" || err != nil || string(data) != old {
					t.Fatalf("during publication: %q, %v", data, err)
				}
			}
			failure := errors.New("interrupted publication")
			for _, interrupt := range []bool{true, false} {
				called := false
				err := publishServerAddress(path, "new.sock", func(tmp, dst string) error {
					called = true
					checkOld()
					data, err := os.ReadFile(tmp)
					if err != nil || string(data) != "new.sock" || filepath.Dir(tmp) != dir || dst != path {
						t.Fatalf("staged address %q at %q -> %q: %v", data, tmp, dst, err)
					}
					if interrupt {
						return failure
					}
					return os.Rename(tmp, dst)
				})
				if !called || (interrupt && !errors.Is(err, failure)) || (!interrupt && err != nil) {
					t.Fatalf("rename called=%v, interrupt=%v, err=%v", called, interrupt, err)
				}
				if interrupt {
					checkOld()
				}
				if matches, err := filepath.Glob(path + ".*"); err != nil || len(matches) != 0 {
					t.Fatalf("temporary addresses %v: %v", matches, err)
				}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "new.sock" {
				t.Fatalf("published address %q: %v", data, err)
			}
			if info, err := os.Stat(path); err != nil || (old != "" && info.Mode().Perm() != 0o600) {
				t.Fatalf("address permissions: %v, %v", info, err)
			}
		})
	}
}

func TestLauncherRejectsTCPBeforeStartup(t *testing.T) {
	t.Setenv("BRIDGECTL_DEV_UNIX_ONLY", "1")
	dir := t.TempDir()
	config := filepath.Join(dir, "bridge.yaml")
	if err := os.WriteFile(config, []byte("server:\n  listen: 127.0.0.1:9445\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{
		{ConfigPath: config},
		{ListenAddr: "127.0.0.1:9445"},
		{SecurityMode: ModeTLS},
		{SecurityMode: ModeMTLS},
		{SecurityMode: ModeSecure},
	} {
		cfg.StateDir = filepath.Join(dir, "unopened")
		if _, err := Start(cfg); err == nil || err.Error() != "DEV server requires the private Unix socket" {
			t.Fatalf("unexpected startup result: %v", err)
		}
		if _, err := os.Lstat(cfg.StateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("startup touched state: %v", err)
		}
	}
}
