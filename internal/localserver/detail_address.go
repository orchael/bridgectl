package localserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// A conditional read returns exactly the current review copy or stale_request.
// Never cache, page together, or substitute a different provider frame.
type detailAddress struct {
	Session  string `json:"sessionId"`
	Request  string `json:"requestId"`
	Revision string `json:"revision"`
	Digest   string `json:"digest"`
	SHA      string `json:"detailSha256"`
}

func (a detailAddress) valid(raw []byte, session string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 5 || a.Session != session || a.Request == "" || a.Revision == "" || len(a.Digest) != 64 || len(a.SHA) != 64 {
		return false
	}
	for _, k := range []string{"sessionId", "requestId", "revision", "digest", "detailSha256"} {
		if fields[k] == nil {
			return false
		}
	}
	return true
}

func (a detailAddress) matches(data []byte) bool {
	var envelope struct {
		Request       json.RawMessage
		DetailSHA256  string
		DetailVersion int
		Complete      bool
		Redacted      bool
	}
	if json.Unmarshal(data, &envelope) != nil || !envelope.Complete || envelope.Redacted || envelope.DetailVersion != 1 || envelope.DetailSHA256 != a.SHA {
		return false
	}
	var current detailAddress
	if json.Unmarshal(envelope.Request, &current) != nil {
		return false
	}
	sum := sha256.Sum256(envelope.Request)
	current.SHA = hex.EncodeToString(sum[:])
	return current == a
}
