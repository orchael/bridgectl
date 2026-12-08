//go:build linux

package receiptadoption

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeFenceBackend struct {
	mu        sync.Mutex
	active    bool
	journal   *Journal
	signer    ed25519.PrivateKey
	authority ed25519.PublicKey
	now       time.Time
}

func (b *fakeFenceBackend) handle(_ context.Context, r LocalRequest) (*Evidence, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.active {
		return nil, ErrPending
	}
	if r.Action == "lookup" {
		return b.journal.Lookup(r.Authorization, r.AuthorizationSignature, b.authority)
	}
	return b.journal.Decide(r.Authorization, r.AuthorizationSignature, b.authority, b.signer, b.now)
}
func startLocal(t *testing.T, s localService) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveLocal(ctx, listener, s) }()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return path
}
func TestLocalPeerAuthenticationAndMissingAuthority(t *testing.T) {
	uid := uint32(os.Geteuid())
	path := startLocal(t, localService{allowedUID: uid})
	for _, action := range []string{"decide", "lookup"} {
		result, err := callLocal(context.Background(), path, LocalRequest{Action: action}, uid)
		if err != nil || result.Status != "pending" || result.Evidence != nil {
			t.Fatalf("missing authority: %+v %v", result, err)
		}
	}
	if _, err := callLocal(context.Background(), path, LocalRequest{Action: "lookup"}, uid+1); err == nil {
		t.Fatal("accepted untrusted server")
	}
	unauthorized := startLocal(t, localService{allowedUID: uid + 1})
	if _, err := callLocal(context.Background(), unauthorized, LocalRequest{Action: "lookup"}, uid); err == nil {
		t.Fatal("accepted unauthorized caller")
	}
}
func TestLocalFenceReplayAndRevocation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	journal, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	authority, authorityPriv, _ := ed25519.GenerateKey(rand.Reader)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Now().Truncate(time.Second)
	a := Authorization{Version: 1, Binding: Binding{OperationID: "op", TenantID: "tenant", ProvisionJobID: "provision", BindJobID: "bind", OrganizationID: "org", InstallationID: "installation", LeaseID: "lease", Generation: 1, InstanceID: "instance", ImageID: "image", DeviceID: "device", KeyID: KeyID(pub), PublicKey: pub}, Decision: "adopted", ExpiresAt: now.Add(20 * time.Second).Unix()}
	msg, _ := AuthorizationBytes(a)
	signature := ed25519.Sign(authorityPriv, msg)
	backend := &fakeFenceBackend{active: true, journal: journal, signer: priv, authority: authority, now: now}
	uid := uint32(os.Geteuid())
	path := startLocal(t, localService{allowedUID: uid, backend: backend})
	request := LocalRequest{Action: "decide", Authorization: a, AuthorizationSignature: signature}
	first, err := callLocal(context.Background(), path, request, uid)
	if err != nil || first.Status != "committed" || !Verify(*first.Evidence, authority) {
		t.Fatalf("decision: %+v %v", first, err)
	}
	duplicate, err := callLocal(context.Background(), path, request, uid)
	if err != nil || duplicate.Status != "committed" || string(duplicate.Evidence.Signature) != string(first.Evidence.Signature) {
		t.Fatalf("duplicate: %+v %v", duplicate, err)
	}
	changed := request
	changed.Authorization.Binding.InstallationID = "substitution"
	reply, err := callLocal(context.Background(), path, changed, uid)
	if err != nil || reply.Status != "pending" {
		t.Fatalf("substitution: %+v %v", reply, err)
	}
	// Reopen durable storage, then lose the lease. Even a previously committed
	// operation must not be returned without the live fence.
	backend.mu.Lock()
	backend.journal, err = Open(dir)
	backend.active = false
	backend.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	path = startLocal(t, localService{allowedUID: uid, backend: backend})
	request.Action = "lookup"
	reply, err = callLocal(context.Background(), path, request, uid)
	if err != nil || reply.Status != "pending" || reply.Evidence != nil {
		t.Fatalf("revoked replay: %+v %v", reply, err)
	}
}
