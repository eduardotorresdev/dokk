package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// O consentimento do OAuth não promete "acesso total": quem autoriza escolhe
// o escopo, que nunca passa do pedido do cliente.
func TestOAuthConsentText(t *testing.T) {
	want := map[string]string{"en": "never more", "es": "nunca más", "pt-BR": "nunca mais"}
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
