//go:build linux

package receiptadoption

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestV2EffectStagingAndReceiptIntegrity(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := CreateEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	authority, priv, _ := ed25519.GenerateKey(rand.Reader)
	device, _, _ := ed25519.GenerateKey(rand.Reader)
	verifier, verifierPrivate, _ := ed25519.GenerateKey(rand.Reader)
	b := BindingV2{Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(device), PublicKey: device}, WorkspaceID: "00000000-0000-4000-8000-000000000001"}
	now := time.Unix(1700000000, 0)
	id := "00000000-0000-4000-8000-000000000002"
	expiry := now.Add(20 * time.Second).Unix()
	activate := EffectFenceV2{Version: 2, Binding: b, Action: "activate", EffectID: id, ActivationID: &id, ExpiresAt: &expiry}
	sign := func(f EffectFenceV2) []byte {
		raw, _ := json.Marshal(f)
		return ed25519.Sign(priv, append([]byte("desktops-bridge-adoption-fence-v2\n"), raw...))
	}
	sig := sign(activate)
	if !VerifyEffectFenceV2(activate, sig, authority, b, now) {
		t.Fatal("valid fence rejected")
	}
	wrong := b
	wrong.WorkspaceID = "00000000-0000-4000-8000-000000000003"
	if VerifyEffectFenceV2(activate, sig, authority, wrong, now) {
		t.Fatal("workspace substitution")
	}
	if VerifyEffectFenceV2(activate, sig, authority, b, now.Add(time.Minute)) {
		t.Fatal("expired fence")
	}
	if err := store.Stage(activate, sig, authority, b, now); !errors.Is(err, ErrPending) {
		t.Fatalf("stage: %v", err)
	}
	store, err = OpenEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Stage(activate, sig, authority, b, now); !errors.Is(err, ErrPending) {
		t.Fatalf("replay: %v", err)
	}
	modified := activate
	modifiedID := "00000000-0000-4000-8000-000000000003"
	modified.EffectID = modifiedID
	modified.ActivationID = &modifiedID
	if err := store.Stage(modified, sign(modified), authority, b, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict: %v", err)
	}
	for _, change := range []struct {
		name    string
		binding BindingV2
	}{
		{name: "different lease", binding: func() BindingV2 { next := b; next.LeaseID = "another-lease"; return next }()},
		{name: "higher generation", binding: func() BindingV2 { next := b; next.Generation++; return next }()},
	} {
		t.Run(change.name, func(t *testing.T) {
			conflicting := EffectFenceV2{Version: 2, Binding: change.binding, Action: "revoke", EffectID: modifiedID, ActivationID: &id}
			if err := store.Stage(conflicting, sign(conflicting), authority, change.binding, now); !errors.Is(err, ErrConflict) {
				t.Fatalf("cross-action binding conflict: %v", err)
			}
		})
	}
	revoke := EffectFenceV2{Version: 2, Binding: b, Action: "revoke", EffectID: modifiedID, ActivationID: &id}
	if err := store.Stage(revoke, sign(revoke), authority, b, now); !errors.Is(err, ErrPending) {
		t.Fatalf("revoke: %v", err)
	}
	if err := store.Stage(activate, sig, authority, b, now); !errors.Is(err, ErrStale) {
		t.Fatalf("late activation: %v", err)
	}
	newer := b
	newer.Generation++
	newer.OperationID = "newer"
	next := activate
	next.Binding = newer
	if err := store.Stage(next, sign(next), authority, newer, now); !errors.Is(err, ErrPending) {
		t.Fatalf("new generation: %v", err)
	}
	if err := store.Stage(revoke, sign(revoke), authority, b, now); !errors.Is(err, ErrStale) {
		t.Fatalf("stale revoke: %v", err)
	}
	receipt := HostReceiptV2{Version: 2, Binding: b, Action: "revoked", EffectID: modifiedID, ActivationID: &id, CheckpointSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	raw, _ := json.Marshal(receipt)
	receiptSig := ed25519.Sign(verifierPrivate, append([]byte("bridge-host-adoption-receipt-v2\n"), raw...))
	if !VerifyHostReceiptV2(receipt, receiptSig, verifier, authority, revoke) {
		t.Fatal("valid receipt rejected")
	}
	receipt.Binding.Generation++
	if VerifyHostReceiptV2(receipt, receiptSig, verifier, authority, revoke) {
		t.Fatal("changed receipt accepted")
	}
}
func TestV2ConcurrentEffectsRemainPending(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := CreateEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	authority, priv, _ := ed25519.GenerateKey(rand.Reader)
	device, _, _ := ed25519.GenerateKey(rand.Reader)
	b := BindingV2{Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "p", BindJobID: "b", OrganizationID: "o", InstallationID: "i", LeaseID: "l", Generation: 1, InstanceID: "host", ImageID: "image", DeviceID: "device", KeyID: KeyID(device), PublicKey: device}, WorkspaceID: "00000000-0000-4000-8000-000000000001"}
	now := time.Unix(1700000000, 0)
	id := "00000000-0000-4000-8000-000000000002"
	rev := "00000000-0000-4000-8000-000000000003"
	expiry := now.Add(20 * time.Second).Unix()
	fences := []EffectFenceV2{{Version: 2, Binding: b, Action: "activate", EffectID: id, ActivationID: &id, ExpiresAt: &expiry}, {Version: 2, Binding: b, Action: "revoke", EffectID: rev, ActivationID: &id}}
	var wg sync.WaitGroup
	for _, f := range fences {
		wg.Add(1)
		go func(f EffectFenceV2) {
			defer wg.Done()
			raw, _ := json.Marshal(f)
			sig := ed25519.Sign(priv, append([]byte("desktops-bridge-adoption-fence-v2\n"), raw...))
			err := store.Stage(f, sig, authority, b, now)
			if !errors.Is(err, ErrPending) && !errors.Is(err, ErrStale) {
				t.Errorf("unsafe result %v", err)
			}
		}(f)
	}
	wg.Wait()
}

func TestV2RollbackRemainsPending(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := CreateEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(dir + "/adoption-effects-v2.db")
	if err != nil {
		t.Fatal(err)
	}
	authority, priv, _ := ed25519.GenerateKey(rand.Reader)
	device, _, _ := ed25519.GenerateKey(rand.Reader)
	b := BindingV2{Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "p", BindJobID: "b", OrganizationID: "o", InstallationID: "i", LeaseID: "l", Generation: 1, InstanceID: "host", ImageID: "image", DeviceID: "device", KeyID: KeyID(device), PublicKey: device}, WorkspaceID: "00000000-0000-4000-8000-000000000001"}
	now := time.Unix(1700000000, 0)
	id := "00000000-0000-4000-8000-000000000002"
	expiry := now.Add(20 * time.Second).Unix()
	f := EffectFenceV2{Version: 2, Binding: b, Action: "activate", EffectID: id, ActivationID: &id, ExpiresAt: &expiry}
	raw, _ := json.Marshal(f)
	sig := ed25519.Sign(priv, append([]byte("desktops-bridge-adoption-fence-v2\n"), raw...))
	if err := store.Stage(f, sig, authority, b, now); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/adoption-effects-v2.db", snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	store, err = OpenEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	// An unanchored snapshot can look valid. It must still never yield a receipt
	// or permission to apply an effect, even when the same request is repeated.
	if err := store.Stage(f, sig, authority, b, now); !errors.Is(err, ErrPending) {
		t.Fatalf("rollback yielded decision: %v", err)
	}
}
