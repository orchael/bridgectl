package receiptadoption

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestHostEffectSignedReconciliationAndIsolation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000005", "00000000-0000-4000-8000-000000000006", "00000000-0000-4000-8000-000000000007"}
	req := HostEffectRequest{OperationID: ids[0], EffectID: ids[1], HostIncarnation: ids[2], SessionID: ids[3], BindingDigest: strings.Repeat("a", 64), Checkpoint: strings.Repeat("b", 64), PayloadDigest: strings.Repeat("c", 64), Action: "start"}
	target := HostEffectTarget{LeaseID: ids[4], Generation: 3, WorkspaceID: ids[5], InstallationID: ids[6]}
	obs := HostEffectObservation{State: "reserved", EffectID: req.EffectID, OperationID: req.OperationID, LeaseID: target.LeaseID, Generation: target.Generation, WorkspaceID: target.WorkspaceID, InstallationID: target.InstallationID, SessionID: req.SessionID, Action: req.Action, Checkpoint: req.Checkpoint, PayloadDigest: req.PayloadDigest}
	var mu sync.Mutex
	mode := "lost"
	count := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != hostEffectPath || r.Header.Get("Authorization") != "Bearer host-token" {
			w.WriteHeader(403)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			count++
			raw, _ := io.ReadAll(r.Body)
			sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-Bridge-Adoption-Host-Signature"))
			if !ed25519.Verify(public, append([]byte(hostEffectDomain), raw...), sig) {
				w.WriteHeader(403)
				return
			}
			var got HostEffectRequest
			if json.Unmarshal(raw, &got) != nil || got != req {
				w.WriteHeader(409)
				return
			}
			if mode == "lost" {
				w.WriteHeader(503)
				return
			}
		} else if r.Method != http.MethodGet || len(r.URL.Query()) != 3 || r.URL.Query().Get("operationId") != req.OperationID || r.URL.Query().Get("effectId") != req.EffectID || r.URL.Query().Get("hostIncarnation") != req.HostIncarnation || r.Header.Get("X-Bridge-Adoption-Binding-Digest") != req.BindingDigest || r.Header.Get("X-Bridge-Adoption-Checkpoint") != req.Checkpoint {
			w.WriteHeader(400)
			return
		}
		switch mode {
		case "pending":
			w.WriteHeader(202)
			return
		case "conflict":
			w.WriteHeader(409)
			return
		case "revoked", "sealed":
			_ = json.NewEncoder(w).Encode(map[string]string{"state": mode})
			return
		case "duplicate":
			_, _ = w.Write([]byte(`{"state":"reserved","state":"reserved"}`))
			return
		}
		value := obs
		if mode == "substitute" {
			value.InstallationID = ids[0]
		}
		if mode == "generation" {
			value.Generation++
		}
		_ = json.NewEncoder(w).Encode(value)
	}))
	defer server.Close()
	client := HostEffectClient{Client: server.Client(), Endpoint: server.URL + hostEffectPath, Token: "host-token", Signer: private, HostPublicKey: public}
	if _, err := client.Reserve(context.Background(), req, target); !errors.Is(err, ErrPending) {
		t.Fatalf("lost response: %v", err)
	}
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	if _, err := client.Lookup(context.Background(), req, target); err != nil {
		t.Fatalf("lookup: %v", err)
	}
	mu.Lock()
	posts := count
	mu.Unlock()
	if posts != 1 {
		t.Fatalf("lookup repeated mutation: %d", posts)
	}
	for _, test := range []struct {
		mode string
		want error
	}{{"pending", ErrPending}, {"conflict", ErrConflict}, {"revoked", ErrStale}, {"sealed", ErrStale}, {"duplicate", ErrPending}, {"substitute", ErrPending}, {"generation", ErrPending}} {
		t.Run(test.mode, func(t *testing.T) {
			mu.Lock()
			mode = test.mode
			mu.Unlock()
			if _, err := client.Lookup(context.Background(), req, target); !errors.Is(err, test.want) {
				t.Fatalf("got %v want %v", err, test.want)
			}
		})
	}
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	changed := req
	changed.PayloadDigest = strings.Repeat("d", 64)
	if _, err := client.Lookup(context.Background(), changed, target); !errors.Is(err, ErrPending) {
		t.Fatalf("changed replay: %v", err)
	}
}
