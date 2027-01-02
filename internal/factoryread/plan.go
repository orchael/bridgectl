// Package factoryread implements a shell-free executor for scoped factory reads.
// A plan is an in-process HTTP request, never evidence about a shell command.
package factoryread

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

const Version = "factory_read_v1"

var ErrDenied = errors.New("factory read requires escalation")

// Operation has no slots for a shell, URL, headers, credentials or local paths.
type Operation struct {
	Kind       string `json:"kind"`
	Repository string `json:"repository"`
	Argument   string `json:"argument"`
}

type Plan struct {
	Operation Operation `json:"operation"`
	Method    string    `json:"method"`
	URL       string    `json:"url"`
}

var (
	repository = regexp.MustCompile(`^orchael/[a-z0-9][a-z0-9_-]{0,62}$`)
	number     = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
	commit     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	ref        = regexp.MustCompile(`^(heads|tags)/[a-zA-Z0-9_-]+([./][a-zA-Z0-9_-]+)*$`)
)

// Compile constructs the entire request from one closed operation. GitHub
// ref lookup uses the singular endpoint, never a prefix search or git config.
func Compile(op Operation) (Plan, error) {
	if op == (Operation{Kind: "dev_status"}) {
		return Plan{op, "HEAD", "https://desktops.orchael.dev/"}, nil
	}
	if !repository.MatchString(op.Repository) {
		return Plan{}, ErrDenied
	}
	base := "https://api.github.com/repos/" + op.Repository
	switch {
	case op.Kind == "pr_view" && number.MatchString(op.Argument):
		base += "/pulls/" + op.Argument
	case op.Kind == "pr_list" && op.Argument == "":
		base += "/pulls?state=open&per_page=30"
	case op.Kind == "commit_lookup" && commit.MatchString(op.Argument):
		base += "/commits/" + op.Argument
	case op.Kind == "ref" && len(op.Argument) <= 128 && ref.MatchString(op.Argument) && !strings.Contains(op.Argument, ".lock"):
		base += "/git/ref/" + op.Argument
	default:
		return Plan{}, ErrDenied
	}
	return Plan{op, "GET", base}, nil
}

// Digest is specific to the typed protocol. Native approval digests are
// opaque and cannot be substituted for it.
func (p Plan) Digest() string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(append([]byte(Version+"\x00"), raw...))
	return hex.EncodeToString(sum[:])
}
