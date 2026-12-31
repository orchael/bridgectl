package claudehooks

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/telemetry"
)

// Parse only the single Bash action that the review surface can represent.
// A duplicate or case-folded field must never silently change the command,
// direction of a decision, or its association with a session.
func bashReview(frame []byte, event Event, cwd string, input json.RawMessage, exact bool) (permissionRequest, bool) {
	var fields, args map[string]json.RawMessage
	if len(frame) > 64<<10 || !utf8.Valid(frame) || !bridge.ValidReviewJSON(frame) ||
		json.Unmarshal(frame, &fields) != nil || json.Unmarshal(input, &args) != nil {
		return permissionRequest{}, false
	}
	for key := range fields {
		if strings.ToLower(key) != key {
			return permissionRequest{}, false
		}
	}
	req := permissionRequest{Event: event, Cwd: cwd}
	for key, value := range args {
		if len(value) == 0 || value[0] != '"' {
			return permissionRequest{}, false
		}
		switch key {
		case "command":
			if json.Unmarshal(value, &req.Command) != nil {
				return permissionRequest{}, false
			}
		case "description":
			if json.Unmarshal(value, &req.Description) != nil {
				return permissionRequest{}, false
			}
		default:
			// Other Bash options (including sandbox changes) remain local.
			return permissionRequest{}, false
		}
	}
	if summary, ok := remoteSummary(cwd, req.Command); ok {
		req.Summary = summary
	}
	return req, req.validBash(exact)
}

// Repeat the eligibility check at the authenticated receiver. Only the
// complete short label may travel through the legacy approval interface.
func (r permissionRequest) validBash(exact bool) bool {
	if len(r.Questions) != 0 || !filepath.IsAbs(r.Cwd) || len(r.Cwd) > 2048 || len(r.Command) > 8192 ||
		len(r.Description) > 512 || strings.TrimSpace(r.Command) == "" {
		return false
	}
	for _, value := range []string{r.Cwd, r.Command, r.Description} {
		if !utf8.ValidString(value) || telemetry.DefaultRedactor(value) != value {
			return false
		}
		for _, c := range value {
			if c == utf8.RuneError || unicode.IsControl(c) || unicode.In(c, unicode.Cf, unicode.Zl, unicode.Zp) {
				return false
			}
		}
	}
	label := "Run once in " + r.Cwd + ": " + r.Command
	if len(label) <= remoteSummaryCap {
		return r.Summary == label
	}
	return exact && r.Summary == "" && r.Event.AgentID == ""
}
