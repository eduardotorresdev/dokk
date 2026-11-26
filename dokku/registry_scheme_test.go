package dokku

import "testing"

func TestSchemeDe(t *testing.T) {
	casos := map[string]string{
		"localhost:5000": "http", "127.0.0.1:5000": "http", "[::1]:5000": "http", "localhost": "http",
		"ghcr.io": "https", "registry.gitlab.com:443": "https", "localhost.evil.com": "https",
	}
	for reg, quer := range casos {
		if got := schemeDe(reg); got != quer {
			t.Errorf("schemeDe(%q) = %q, quer %q", reg, got, quer)
		}
	}
}
