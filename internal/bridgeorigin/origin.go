package bridgeorigin

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

// Canonical validates an HTTPS Bridge origin and normalizes hostname case.
func Canonical(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("bridge URL must be an HTTPS origin")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", errors.New("bridge URL must be an HTTPS origin")
	}
	if port := u.Port(); port != "" && port != "443" {
		return "https://" + net.JoinHostPort(host, port), nil
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host, nil
}
