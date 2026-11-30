package bridgeorigin

import (
	"errors"
	"net/url"
	"strings"
)

// Canonical validates an HTTPS Bridge origin and normalizes hostname case.
func Canonical(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("bridge URL must be an HTTPS origin")
	}
	return "https://" + strings.ToLower(u.Host), nil
}
