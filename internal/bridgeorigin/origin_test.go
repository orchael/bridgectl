package bridgeorigin

import "testing"

func TestCanonicalHTTPSPortAndIPv6(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{"https://BRIDGE.example:443/", "https://bridge.example"},
		{"https://bridge.example:8443", "https://bridge.example:8443"},
		{"https://[2001:db8::1]:443", "https://[2001:db8::1]"},
		{"https://[2001:db8::1]:8443", "https://[2001:db8::1]:8443"},
	} {
		got, err := Canonical(tt.raw)
		if err != nil || got != tt.want {
			t.Errorf("Canonical(%q) = %q, %v; want %q", tt.raw, got, err, tt.want)
		}
	}
}
