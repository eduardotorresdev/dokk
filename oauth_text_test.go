package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// O consentimento do OAuth não promete "acesso total": o token tem o mesmo
// acesso de quem autoriza (um membro só as apps dele).
func TestOAuthConsentText(t *testing.T) {
	want := map[string]string{"en": "the same access you have", "es": "el mismo acceso que tienes", "pt-BR": "o mesmo acesso que você tem"}
	for lang, phrase := range want {
		b, err := os.ReadFile(filepath.Join("ui/src/locales", lang, "settings.js"))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.Contains(line, `"settings.oauth.`) {
				continue
			}
			low := strings.ToLower(line)
			for _, bad := range []string{"full access", "acceso total", "acesso total"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s: %s", lang, strings.TrimSpace(line))
				}
			}
			if strings.Contains(line, `"settings.oauth.text"`) && !strings.Contains(line, phrase) {
				t.Errorf("%s: settings.oauth.text sem %q: %s", lang, phrase, strings.TrimSpace(line))
			}
		}
	}
}
