package swarm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseBodySize(t *testing.T) {
	for in, want := range map[string]int64{"50MB": 50 << 20, "50mb": 50 << 20, " 512 KB ": 512 << 10, "2GB": 2 << 30, "1048576": 1 << 20, "1KiB": 1 << 10, "1TB": 1 << 40, "1024": 1024} {
		if got, err := ParseBodySize(in); err != nil || got != want {
			t.Errorf("%q = %d %v, quer %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "512", "1023", "-1MB", "50 megas", "5.5MB", "2TB", "999999999999TB", "50MB; respond 200", "1e3", "MB"} {
		var be *BodyLimitError
		if _, err := ParseBodySize(in); !errors.As(err, &be) {
			t.Errorf("%q devia ser recusado: %v", in, err)
		}
	}
	if FormatLogSize(50<<20) != "50MB" || FormatLogSize(1<<40) != "1TB" || FormatLogSize(1536<<30) != "1536GB" {
		t.Fatal("formato")
	}
}

func TestGenerateCaddyfileBodyLimit(t *testing.T) {
	got := GenerateCaddyfile([]site{
		{Service: "web-prod", Domains: []string{"web.example.com"}, BodyLimit: 50 << 20},
		{Service: "api-prod", Domains: []string{"api.example.com"}},
	}, "")
	if !strings.Contains(got, "\t\trequest_body {\n\t\t\tmax_size 52428800\n\t\t}\n\t\treverse_proxy {file./etc/caddy/routes/web-prod}") {
		t.Errorf("faltou o limite antes do reverse_proxy:\n%s", got)
	}
	if strings.Count(got, "request_body") != 1 {
		t.Errorf("o limite de uma app vazou para a outra:\n%s", got)
	}
}

func TestBodyLimitStoresAndRollsBack(t *testing.T) {
	c, s, r, _ := mtlsFixture(t)
	ctx := context.Background()
	info, err := c.SetBodyLimit(ctx, r, "50MB")
	if err != nil || !info.Enabled || info.Bytes != 50<<20 || info.Size != "50MB" || !strings.Contains(info.Default, "no limit") {
		t.Fatalf("set: %+v %v", info, err)
	}
	if got, _ := c.ShowBodyLimit(ctx, r); got.Bytes != 50<<20 {
		t.Fatalf("show: %+v", got)
	}
	var be *BodyLimitError
	if _, err := c.SetBodyLimit(ctx, r, "muito"); !errors.As(err, &be) {
		t.Fatalf("tamanho inválido aceito: %v", err)
	}
	// O Caddy recusa: o limite anterior volta.
	s.rules["docker inspect -f {{json .NetworkSettings.Networks}}"] = `{"bridge":{}}`
	s.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: adapting config: nope"
	var ce *CaddyConfigError
	if _, err := c.SetBodyLimit(ctx, r, "10MB"); !errors.As(err, &ce) {
		t.Fatalf("erro: %v", err)
	}
	if got, _ := c.ShowBodyLimit(ctx, r); got.Bytes != 50<<20 {
		t.Fatalf("o limite anterior não voltou: %+v", got)
	}
	delete(s.rules, "docker exec dokk-caddy caddy validate")
	if info, err = c.RemoveBodyLimit(ctx, r); err != nil || info.Enabled {
		t.Fatalf("remove: %+v %v", info, err)
	}
	// Doc ilegível: o Caddyfile não é gerado (nada de tirar um limite sem querer).
	db, _ := c.data()
	must(t, db.Put("body-limit", "isto não é um mapa"))
	if err := c.SyncProxy(ctx); err == nil {
		t.Fatal("sync seguiu com o doc ilegível")
	}
}

func TestBodyLimitFollowsEnvLifecycle(t *testing.T) {
	c, _, r, _ := mtlsFixture(t)
	ctx := context.Background()
	if _, err := c.SetBodyLimit(ctx, r, "1MB"); err != nil {
		t.Fatal(err)
	}
	to := Ref{"web2", "prod"}
	c.copyProxyConf(r, to)
	if all, _ := docMap[int64](c, "body-limit"); len(all) != 2 || all["web2/prod"] != 1<<20 {
		t.Fatalf("copia: %v", all)
	}
	c.dropProxyConf(r)
	if all, _ := docMap[int64](c, "body-limit"); len(all) != 1 || all["web/prod"] != 0 {
		t.Fatalf("drop: %v", all)
	}
}
