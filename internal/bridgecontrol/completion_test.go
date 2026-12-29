package bridgecontrol

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompletionSelection(t *testing.T) {
	handler := func(context.Context, io.ReadWriteCloser, CompletionChannel, [32]byte) {}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer ts.Close()
	state := func() *tls.ConnectionState {
		client := ts.Client()
		client.CloseIdleConnections()
		r, err := client.Get(ts.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		return r.TLS
	}
	s := state()
	if completionOffer(s, nil) != nil || completionOffer(nil, handler) != nil || completionOffer(&tls.ConnectionState{}, handler) != nil {
		t.Fatal("unexpected offer")
	}
	offer := completionOffer(s, handler)
	if offer == nil {
		t.Fatal("missing offer")
	}
	scope := CompletionChannel{completionProtocol, "org", "installation", 9007199254740993}
	ack := helloAckPayload{OrganizationID: scope.Organization, InstallationID: scope.Installation}
	if _, key, err := selectedCompletion(s, offer, &ack); err != nil || key != nil {
		t.Fatal("legacy peer activated")
	}
	p := completionHello{completionProtocol, completionBinding(s, "selected", scope), "9007199254740993"}
	ack.Completion = &p
	if got, key, err := selectedCompletion(s, offer, &ack); err != nil || got != scope || len(key) != 32 {
		t.Fatal("selection failed")
	}
	if _, _, err := selectedCompletion(s, nil, &ack); err == nil {
		t.Fatal("unsolicited selection")
	}
	if _, _, err := selectedCompletion(state(), offer, &ack); err == nil {
		t.Fatal("cross-connection replay")
	}
	for _, change := range []func(*helloAckPayload){
		func(a *helloAckPayload) { a.OrganizationID = "other" },
		func(a *helloAckPayload) { a.InstallationID = "other" },
		func(a *helloAckPayload) { a.Completion.Generation = "09007199254740993" },
		func(a *helloAckPayload) { a.Completion.Generation = "9007199254740994" },
		func(a *helloAckPayload) { a.Completion.Protocol = "other" },
		func(a *helloAckPayload) { a.Completion.Binding = offer.Binding },
	} {
		a, b := ack, p
		a.Completion = &b
		change(&a)
		if _, _, err := selectedCompletion(s, offer, &a); err == nil {
			t.Fatal("accepted altered selection")
		}
	}
}

func TestCompletionIsolation(t *testing.T) {
	current := true
	s := newCompletionStream(t.Context(), nil, func() bool { return current })
	defer s.cancel()
	frame := make([]byte, 37)
	frame[3] = 1
	if s.offer(frame[:36]) || !s.offer(frame) || s.offer(frame) {
		t.Fatal("frame length or queue bound")
	}
	current = false
	if _, err := s.Read(frame); err == nil {
		t.Fatal("stale buffered delivery")
	}
	if _, err := s.Write(frame); err == nil {
		t.Fatal("stale send")
	}
	current = true
	s.cancel()
	if s.offer(frame) {
		t.Fatal("resumed closed stream")
	}
	if _, err := s.Read(frame); err == nil {
		t.Fatal("read past disconnect")
	}
}
