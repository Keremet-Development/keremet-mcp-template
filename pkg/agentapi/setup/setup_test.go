package setup

import (
	"strings"
	"testing"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
)

func env(kv ...string) Getenv {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

const pub = `-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEAGb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=\n-----END PUBLIC KEY-----`

func TestModes(t *testing.T) {
	s, err := Load(env("AUTH_MODE", "user_token", "SERVICE_TOKEN", "k", "SYSTEM_URL", "http://sys/"), Proxy)
	if err != nil || s.UserAuth != "passthrough" || s.UpstreamAuth != auth.SystemForward || !s.ClientOption || s.SystemURL != "http://sys" {
		t.Fatalf("user_token: %v %+v", err, s)
	}
	if err := s.Check(false, false); err != nil {
		t.Fatal(err)
	}
	s, _ = Load(env("AUTH_MODE", "user_token", "SERVICE_TOKEN", "k", "REQUIRE_PLATFORM_KEY", "true", "SYSTEM_URL", "x"), Proxy)
	if s.ClientOption {
		t.Fatal("REQUIRE_PLATFORM_KEY — ключ обязателен")
	}
	s, _ = Load(env("AUTH_MODE", "service_token", "SERVICE_TOKEN", "k", "SYSTEM_TOKEN", "t", "SYSTEM_URL", "x"), Proxy)
	if err := s.Check(false, false); err == nil || !strings.Contains(err.Error(), "открытые") {
		t.Fatalf("служебный ключ без человека — только открытые данные: %v", err)
	}
	if err := s.Check(true, false); err != nil {
		t.Fatal(err)
	}

	s, err = Load(env("CLIENT_AUTH", "multi", "PLATFORM_0_KEY", "a", "PLATFORM_0_NAME", "kyzmat", "PLATFORM_3_KEY", "b",
		"USER_AUTH", "jwt", "UPSTREAM_AUTH", "on_behalf", "SYSTEM_TOKEN", "t", "SYSTEM_URL", "x",
		"ISSUER_0_ISS", "kyzmat-ai", "ISSUER_0_PUBLIC_KEY", pub, "ISSUER_0_ALGS", "EdDSA", "ISSUER_0_ROLES", "kyzmat", "ISSUER_0_CONSENT", "true",
		"SYSTEM_ID", "179", "ALLOWED_ROLES", "1, 3", "KYZMAT_SUPER_R_ID", "2", "SERVER_AUDIENCE", "system:179"), Proxy)
	if err != nil || len(s.ClientKeys) != 2 || s.ClientKeys[0].Name != "kyzmat" || len(s.Issuers) != 1 {
		t.Fatalf("оси: %v %+v", err, s)
	}
	if r, ok := s.Issuers[0].Roles.(auth.KyzmatRoles); !ok || r.Super != "2" {
		t.Fatalf("суперроль Kyzmat AI: %+v", s.Issuers[0].Roles)
	}
	if err := s.Check(false, true); err != nil {
		t.Fatal(err)
	}
	if g, err := s.Gate(nil, nil); err == nil || g == nil {
		t.Fatalf("Gate без хранилища: %v", err)
	}

	bad := []Getenv{
		env("USER_AUTH", "jwt", "SYSTEM_URL", "x"),
		env("AUTH_MODE", "magic", "SYSTEM_URL", "x"),
		env("AUTH_MODE", "user_token"),
		env("UPSTREAM_AUTH", "service", "SYSTEM_URL", "x"),
		env("CLIENT_AUTH", "static", "SYSTEM_URL", "x"),
		env("USER_AUTH", "jwt", "ISSUER_0_ISS", "x", "ISSUER_0_PUBLIC_KEY", pub, "ISSUER_0_ROLES", "kyzmat", "SYSTEM_ID", "abc", "SYSTEM_URL", "x"),
		env("ENV", "production", "SYSTEM_URL", "x"),
		env("USER_AUTH", "jwt", "ISSUER_0_ISS", "x", "ISSUER_0_PUBLIC_KEY", pub, "ISSUER_0_ROLES", "kyzmat", "SYSTEM_ID", "1",
			"ALLOWED_ROLES", "*", "KYZMAT_SUPER_R_ID", "admin", "SYSTEM_URL", "x"),
	}
	for i, g := range bad {
		if _, err := Load(g, Proxy); err == nil {
			t.Errorf("%d: ждали ошибку", i)
		}
	}
	// опасное сочетание не стартует
	s, _ = Load(env("CLIENT_AUTH", "static", "PLATFORM_KEY", "k", "USER_AUTH", "passthrough", "UPSTREAM_AUTH", "service", "SYSTEM_TOKEN", "t", "SYSTEM_URL", "x"), Proxy)
	if err := s.Check(false, false); err == nil {
		t.Fatal("passthrough + service")
	}
	// самостоятельный: без SYSTEM_URL, без UPSTREAM_AUTH
	if _, err := Load(env("CLIENT_AUTH", "static", "PLATFORM_KEY", "k", "USER_AUTH", "jwt", "ISSUER_0_ISS", "x", "ISSUER_0_PUBLIC_KEY", pub, "ISSUER_0_ALGS", "EdDSA"), Standalone); err != nil {
		t.Fatal(err)
	}
}
