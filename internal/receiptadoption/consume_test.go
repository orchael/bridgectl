package receiptadoption

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestConsumeClientSignedTLSReconciliation(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	id := "00000000-0000-4000-8000-000000000001"
	effect := "00000000-0000-4000-8000-000000000002"
	host := "00000000-0000-4000-8000-000000000003"
	request := ConsumeRequest{OperationID: id, BindingDigest: strings.Repeat("a", 64), EffectID: effect, Action: "activate", HostIncarnation: host, PreviousCheckpoint: strings.Repeat("0", 64), NextCheckpoint: strings.Repeat("b", 64)}
	signed, _ := consumeBytes(request)
	hash := sha256.Sum256(signed)
	if hex.EncodeToString(hash[:]) != "660a5265fe3049580972978a3a026ebcc218175e767104209fc3c8149b8bd4a0" {
		t.Fatal("Desktops JavaScript digest vector mismatch")
	}
	result := ConsumeObservation{State: "checkpoint_recorded", OperationID: id, BindingDigest: request.BindingDigest, EffectID: effect, Action: request.Action, HostIncarnation: host, PreviousCheckpoint: request.PreviousCheckpoint, Checkpoint: request.NextCheckpoint, RequestDigest: hex.EncodeToString(hash[:])}
	var mu sync.Mutex
	mode := "ok"
	accepted := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/machine/v2/bridge-key-adoptions/consume" || r.Header.Get("Authorization") != "Bearer host-token" {
			w.WriteHeader(403)
			return
		}
		if r.Method == "POST" {
			body, _ := io.ReadAll(r.Body)
			signature, err := base64.StdEncoding.DecodeString(r.Header.Get("X-Bridge-Adoption-Host-Signature"))
			if err != nil || !ed25519.Verify(public, append([]byte(consumeDomain), body...), signature) {
				w.WriteHeader(403)
				return
			}
			mu.Lock()
			accepted = true
			current := mode
			mu.Unlock()
			if current == "lost" {
				w.WriteHeader(503)
				return
			}
		} else if r.URL.Query().Get("operationId") != id || r.URL.Query().Get("effectId") != effect || r.Header.Get("X-Bridge-Adoption-Binding-Digest") != request.BindingDigest {
			w.WriteHeader(409)
			return
		}
		mu.Lock()
		current, wasAccepted := mode, accepted
		mu.Unlock()
		if !wasAccepted || current == "pending" {
			w.WriteHeader(202)
			_, _ = w.Write([]byte(`{"state":"pending"}`))
			return
		}
		if current == "conflict" {
			w.WriteHeader(409)
			return
		}
		if current == "duplicate" {
			_, _ = w.Write([]byte(`{"state":"checkpoint_recorded","state":"checkpoint_recorded"}`))
			return
		}
		modified := result
		if current == "substitute" {
			modified.HostIncarnation = "00000000-0000-4000-8000-000000000004"
		}
		_ = json.NewEncoder(w).Encode(modified)
	}))
	defer server.Close()
	c := ConsumeClient{Client: server.Client(), Endpoint: server.URL + "/api/machine/v2/bridge-key-adoptions/consume", Token: "host-token", Signer: private, HostPublicKey: public}
	mu.Lock()
	mode = "lost"
	mu.Unlock()
	if _, err := c.Consume(context.Background(), request); !errors.Is(err, ErrPending) {
		t.Fatalf("lost reply: %v", err)
	}
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	if _, err := c.Lookup(context.Background(), request); err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if _, err := c.Consume(context.Background(), request); err != nil {
		t.Fatalf("exact replay: %v", err)
	}
	changed := request
	changed.NextCheckpoint = strings.Repeat("c", 64)
	if _, err := c.Lookup(context.Background(), changed); !errors.Is(err, ErrPending) {
		t.Fatalf("changed checkpoint accepted: %v", err)
	}
	for _, m := range []string{"pending", "substitute", "duplicate"} {
		mu.Lock()
		mode = m
		mu.Unlock()
		if _, err := c.Lookup(context.Background(), request); !errors.Is(err, ErrPending) {
			t.Fatalf("%s: %v", m, err)
		}
	}
	mu.Lock()
	mode = "conflict"
	mu.Unlock()
	if _, err := c.Consume(context.Background(), request); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict: %v", err)
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	wrong := c
	wrong.HostPublicKey = other
	if _, err := wrong.Consume(context.Background(), request); !errors.Is(err, ErrPending) {
		t.Fatal("wrong host signer accepted")
	}
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Lookup(context.Background(), request); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}
