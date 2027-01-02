package factoryread

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Result deliberately omits response text, titles, headers, errors and tokens.
type Result struct {
	Plan   Plan   `json:"plan"`
	Status int    `json:"status"`
	Pulls  []Pull `json:"pulls,omitempty"`
	SHA    string `json:"sha,omitempty"`
}

type Pull struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Merged bool   `json:"merged,omitempty"`
}

func execute(ctx context.Context, transport http.RoundTripper, p Plan, token string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, p.Method, p.URL, nil)
	if err != nil {
		return Result{}, ErrDenied
	}
	if req.URL.Host == "api.github.com" && token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// One transaction only. Never follow redirects or consult ambient proxies,
	// cookies, git/gh configuration, SSH helpers or repository-controlled files.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return Result{}, ErrDenied
	}
	defer func() { _ = resp.Body.Close() }()
	result := Result{Plan: p, Status: resp.StatusCode}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return Result{}, ErrDenied
	}
	if p.Operation.Kind == "dev_status" {
		return result, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Result{}, ErrDenied
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return Result{}, ErrDenied
	}
	switch p.Operation.Kind {
	case "pr_view":
		var pull Pull
		if json.Unmarshal(data, &pull) != nil || strconv.Itoa(pull.Number) != p.Operation.Argument {
			return Result{}, ErrDenied
		}
		result.Pulls = []Pull{pull}
	case "pr_list":
		if json.Unmarshal(data, &result.Pulls) != nil || result.Pulls == nil || len(result.Pulls) > 30 {
			return Result{}, ErrDenied
		}
	case "commit_lookup", "ref":
		var item struct {
			SHA    string
			Ref    string
			Object struct{ SHA string }
		}
		if json.Unmarshal(data, &item) != nil {
			return Result{}, ErrDenied
		}
		result.SHA = item.SHA
		if p.Operation.Kind == "ref" {
			if item.Ref != "refs/"+p.Operation.Argument {
				return Result{}, ErrDenied
			}
			result.SHA = item.Object.SHA
		} else if item.SHA != p.Operation.Argument {
			return Result{}, ErrDenied
		}
		if !commit.MatchString(result.SHA) {
			return Result{}, ErrDenied
		}
	default:
		return Result{}, ErrDenied
	}
	for _, pull := range result.Pulls {
		if pull.Number <= 0 || (pull.State != "open" && pull.State != "closed") {
			return Result{}, ErrDenied
		}
	}
	return result, nil
}

var direct = &http.Transport{DisableKeepAlives: true, DisableCompression: true, TLSHandshakeTimeout: 3 * time.Second, MaxResponseHeaderBytes: 32 << 10}
