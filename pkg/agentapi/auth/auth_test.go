package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

var now = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

type signer struct {
	kid    string
	method jwt.SigningMethod
	key    crypto.Signer
}

func (s signer) sign(t *testing.T, claims jwt.MapClaims, typ string) string {
	t.Helper()
	tok := jwt.NewWithClaims(s.method, claims)
	tok.Header["kid"] = s.kid
	if typ != "" {
		tok.Header["typ"] = typ
	}
	out, err := tok.SignedString(s.key)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jwk(s signer) map[string]any {
	switch k := s.key.Public().(type) {
	case *rsa.PublicKey:
		return map[string]any{"kty": "RSA", "kid": s.kid, "n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
	case *ecdsa.PublicKey:
		size := (k.Curve.Params().BitSize + 7) / 8
		return map[string]any{"kty": "EC", "kid": s.kid, "crv": k.Curve.Params().Name, "x": b64(k.X.FillBytes(make([]byte, size))), "y": b64(k.Y.FillBytes(make([]byte, size)))}
	case ed25519.PublicKey:
		return map[string]any{"kty": "OKP", "kid": s.kid, "crv": "Ed25519", "x": b64(k)}
	}
	return nil
}

func keys(t *testing.T) (rsaS, ecS, edS signer) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	_, dk, _ := ed25519.GenerateKey(rand.Reader)
	return signer{"r1", jwt.SigningMethodRS256, rk}, signer{"e1", jwt.SigningMethodES256, ek}, signer{"d1", jwt.SigningMethodEdDSA, dk}
}

func jwksServer(t *testing.T, hits *atomic.Int32, ss ...signer) string {
	var list []any
	for _, s := range ss {
		list = append(list, jwk(s))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": list})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func claims(iss string, extra ...any) jwt.MapClaims {
	c := jwt.MapClaims{"iss": iss, "sub": "21001199000001", "name": "Асанов Бакыт", "exp": now.Add(time.Hour).Unix(), "iat": now.Unix()}
	for i := 0; i+1 < len(extra); i += 2 {
		c[extra[i].(string)] = extra[i+1]
	}
	return c
}

func reasonOf(err error) string {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae.Reason
	}
	if err == nil {
		return ""
	}
	return "other: " + err.Error()
}

func TestIssuersVerify(t *testing.T) {
	rs, es, ed := keys(t)
	var hits atomic.Int32
	url := jwksServer(t, &hits, rs, es, ed)
	is := Issuers{
		{Name: "kyzmat", Iss: "kyzmat-ai", Keys: &JWKS{URL: url}, Algs: []string{"RS256", "ES256", "EdDSA"}, Consent: true},
		{Name: "other", Iss: "other", Keys: &JWKS{URL: url}, Audience: "our-mcp"},
	}
	if err := is.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, s := range []signer{rs, es, ed} {
		v, err := is.Verify(ctx, s.sign(t, claims("kyzmat-ai"), ""), Login, now)
		if err != nil || v.Subject != "21001199000001" || v.Issuer.Name != "kyzmat" {
			t.Errorf("%s: %v", s.method.Alg(), err)
		}
	}
	pub, _ := x509.MarshalPKIXPublicKey(rs.key.Public())
	hmacWithPublic := jwt.NewWithClaims(jwt.SigningMethodHS256, claims("kyzmat-ai"))
	hmacWithPublic.Header["kid"] = "r1"
	confused, _ := hmacWithPublic.SignedString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))
	noneTok, _ := jwt.NewWithClaims(jwt.SigningMethodNone, claims("kyzmat-ai")).SignedString(jwt.UnsafeAllowNoneSignatureType)
	_, other, _ := keys(t)
	cases := []struct {
		name, token string
		purpose     Purpose
		want        string
	}{
		{"чужой издатель", rs.sign(t, claims("evil"), ""), Login, apierr.ReasonIssuerUntrusted},
		{"истёк", rs.sign(t, claims("kyzmat-ai", "exp", now.Add(-2*time.Minute).Unix()), ""), Login, apierr.ReasonTokenExpired},
		{"в пределах запаса часов", rs.sign(t, claims("kyzmat-ai", "exp", now.Add(-30*time.Second).Unix()), ""), Login, ""},
		{"без exp", rs.sign(t, jwt.MapClaims{"iss": "kyzmat-ai", "sub": "1"}, ""), Login, apierr.ReasonTokenInvalid},
		{"nbf в будущем", rs.sign(t, claims("kyzmat-ai", "nbf", now.Add(time.Hour).Unix()), ""), Login, apierr.ReasonTokenInvalid},
		{"без sub", rs.sign(t, jwt.MapClaims{"iss": "kyzmat-ai", "exp": now.Add(time.Hour).Unix()}, ""), Login, apierr.ReasonTokenInvalid},
		{"HS256 открытым ключом", confused, Login, apierr.ReasonTokenInvalid},
		{"alg none", noneTok, Login, apierr.ReasonTokenInvalid},
		{"чужой ключ с тем же kid", signer{"e1", jwt.SigningMethodES256, other.key}.sign(t, claims("kyzmat-ai"), ""), Login, apierr.ReasonTokenInvalid},
		{"ES256 у издателя только RS256", es.sign(t, claims("other", "aud", "our-mcp"), ""), Login, apierr.ReasonTokenInvalid},
		{"aud не наш", rs.sign(t, claims("other", "aud", "someone"), ""), Login, apierr.ReasonTokenInvalid},
		{"aud наш", rs.sign(t, claims("other", "aud", []string{"x", "our-mcp"}), ""), Login, ""},
		{"согласие вместо входа", rs.sign(t, claims("kyzmat-ai"), ConsentType), Login, apierr.ReasonTokenInvalid},
		{"вход вместо согласия", rs.sign(t, claims("kyzmat-ai"), ""), Consent, apierr.ReasonConsentInvalid},
		{"согласие", rs.sign(t, claims("kyzmat-ai"), ConsentType), Consent, ""},
		{"согласие от не подписывающего", rs.sign(t, claims("other", "aud", "our-mcp"), ConsentType), Consent, apierr.ReasonConsentInvalid},
		{"мусор", "abc.def.ghi", Login, apierr.ReasonTokenInvalid},
	}
	for _, c := range cases {
		_, err := is.Verify(ctx, c.token, c.purpose, now)
		if got := reasonOf(err); got != c.want {
			t.Errorf("%s: %q, ждали %q", c.name, got, c.want)
		}
	}
}

func TestJWKSCache(t *testing.T) {
	rs, _, _ := keys(t)
	var hits atomic.Int32
	cur := now
	j := &JWKS{URL: jwksServer(t, &hits, rs), now: func() time.Time { return cur }}
	ctx := context.Background()
	if _, err := j.Key(ctx, "r1"); err != nil || hits.Load() != 1 {
		t.Fatal(err, hits.Load())
	}
	_, _ = j.Key(ctx, "r1")
	if _, err := j.Key(ctx, "unknown"); !errors.Is(err, errUnknownKID) || hits.Load() != 1 {
		t.Fatalf("незнакомый kid сразу после чтения — без перезапроса: %v %d", err, hits.Load())
	}
	cur = cur.Add(2 * time.Minute)
	_, _ = j.Key(ctx, "unknown")
	if hits.Load() != 2 {
		t.Fatalf("через минуту — перезапрос: %d", hits.Load())
	}
	cur = cur.Add(20 * time.Minute)
	j.URL = "http://127.0.0.1:1/jwks"
	if _, err := j.Key(ctx, "r1"); err != nil {
		t.Fatalf("JWKS недоступен — прежние ключи: %v", err)
	}
	if _, err := (&JWKS{URL: "http://127.0.0.1:1/jwks"}).Key(ctx, "r1"); err == nil || errors.Is(err, errUnknownKID) {
		t.Fatalf("недоступен без прежних — ошибка инфраструктуры: %v", err)
	}
}

func TestKyzmatRoles(t *testing.T) {
	k := KyzmatRoles{SystemID: "179", Allowed: []string{"1", "3"}}
	cases := []struct {
		roles any
		want  string
		ok    bool
	}{
		{[]any{map[string]any{"system_id": 179.0, "role_id": 1.0}, map[string]any{"system_id": 5.0, "role_id": 9.0}}, "1", true},
		{[]any{map[string]any{"system_id": "179", "role_id": "3"}}, "3", true},
		{[]any{map[string]any{"system_id": 179.0, "role_id": 2.0}}, "", false},
		{[]any{map[string]any{"system_id": 179.0, "role_id": 1.0}, map[string]any{"system_id": 179.0, "role_id": 3.0}}, "", false},
		{[]any{map[string]any{"system_id": 5.0, "role_id": 1.0}}, "", false},
		{[]any{map[string]any{"system_id": 179.0}}, "", false},
		{"admin", "", false},
		{nil, "", false},
	}
	for i, c := range cases {
		roles, ok := k.Roles(jwt.MapClaims{"roles": c.roles, "role": "admin"})
		if ok != c.ok || (ok && roles[0] != c.want) {
			t.Errorf("%d: %v %v", i, roles, ok)
		}
	}
	anyRole := KyzmatRoles{SystemID: "179", Allowed: []string{AnyRole}}
	if r, ok := anyRole.Roles(jwt.MapClaims{"roles": []any{map[string]any{"system_id": 179.0, "role_id": 7.0}}}); !ok || r[0] != "7" {
		t.Error("* — любая роль")
	}
	cr := ClaimRoles{Path: "realm_access.roles", Allowed: []string{"hr", "admin"}}
	if r, ok := cr.Roles(jwt.MapClaims{"realm_access": map[string]any{"roles": []any{"user", "hr"}}}); !ok || len(r) != 1 || r[0] != "hr" {
		t.Errorf("claim roles: %v %v", r, ok)
	}
}

// Суперроль Kyzmat AI (role = KYZMAT_SUPER_R_ID): roles не проверяются, даже пустой; учётка не обязательна.
func TestKyzmatSuper(t *testing.T) {
	rs, _, _ := keys(t)
	var hits atomic.Int32
	url := jwksServer(t, &hits, rs)
	var looked int
	u := &JWTUser{Now: func() time.Time { return now },
		Issuers: Issuers{{Name: "kyzmat", Iss: "kyzmat-ai", Keys: &JWKS{URL: url}, Roles: KyzmatRoles{SystemID: "179", Allowed: []string{"1"}, Super: "2"}}},
		Linked: func(_ context.Context, sub string) (*caller.User, error) {
			looked++
			if sub == "21001199000002" {
				return &caller.User{ID: "42", Name: "Из системы"}, nil
			}
			return nil, nil
		}}
	ctx := context.Background()
	for _, roles := range []any{[]any{}, nil, []any{map[string]any{"system_id": 179, "role_id": 9}}} {
		got, denied, err := u.Authenticate(ctx, rs.sign(t, claims("kyzmat-ai", "role", 2, "roles", roles), ""))
		if err != nil || denied != "" || !got.Super || len(got.Roles) != 0 {
			t.Fatalf("суперроль с roles=%v: %+v %q %v", roles, got, denied, err)
		}
	}
	got, _, _ := u.Authenticate(ctx, rs.sign(t, claims("kyzmat-ai", "role", "2", "sub", "21001199000002", "roles", []any{}), ""))
	if !got.Super || got.ID != "42" || got.Name != "Из системы" {
		t.Fatalf("суперроль с учёткой: %+v", got)
	}
	if _, denied, _ := u.Authenticate(ctx, rs.sign(t, claims("kyzmat-ai", "role", 1, "roles", []any{}), "")); denied != apierr.ReasonRoleNotAllowed {
		t.Fatalf("другая роль Kyzmat AI без roles — закрыто: %q", denied)
	}
	u.Issuers[0].Roles = KyzmatRoles{SystemID: "179", Allowed: []string{"1"}}
	if _, denied, _ := u.Authenticate(ctx, rs.sign(t, claims("kyzmat-ai", "role", 2, "roles", []any{}), "")); denied != apierr.ReasonRoleNotAllowed {
		t.Fatalf("суперроль не задана — role не даёт доступа: %q", denied)
	}
	if looked == 0 {
		t.Fatal("учётку суперроли всё равно ищем — имя и id из системы")
	}
}

func TestStoreKeys(t *testing.T) {
	key := "kpk_acme_s3cr3t"
	sum := sha256.Sum256([]byte(key))
	store := storeFunc(func(_ context.Context, id string) (*StoredKey, error) {
		switch id {
		case "acme":
			return &StoredKey{ID: "acme", Name: "Acme", Hash: sum}, nil
		case "old":
			return &StoredKey{ID: "old", Hash: sha256.Sum256([]byte("kpk_old_x")), RevokedAt: now.Add(-time.Hour)}, nil
		}
		return nil, nil
	})
	s := StoreKeys{Store: store, Now: func() time.Time { return now }}
	ctx := context.Background()
	if c, _ := s.Identify(ctx, key); c == nil || c.Name != "Acme" {
		t.Fatal("свой ключ")
	}
	for _, bad := range []string{"kpk_acme_wrong", "kpk_old_x", "kpk_none_x", "acme", "kpk__x"} {
		if c, _ := s.Identify(ctx, bad); c != nil {
			t.Errorf("%s принят", bad)
		}
	}
}

type storeFunc func(context.Context, string) (*StoredKey, error)

func (f storeFunc) Lookup(ctx context.Context, id string) (*StoredKey, error) { return f(ctx, id) }

func TestGuard(t *testing.T) {
	rs, _, _ := keys(t)
	var hits atomic.Int32
	url := jwksServer(t, &hits, rs)
	g := &Guard{
		Client: ClientKeys{{ID: "kyzmat", Name: "Kyzmat AI", Key: "platform-key"}, {ID: "old", Key: "old-key"}},
		User: &JWTUser{Now: func() time.Time { return now }, Issuers: Issuers{{Name: "kyzmat", Iss: "kyzmat-ai", Keys: &JWKS{URL: url},
			Roles: KyzmatRoles{SystemID: "179", Allowed: []string{"1"}}}}},
	}
	var got caller.Caller
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = caller.From(r.Context()) }))
	do := func(key, bearer string) (int, map[string]any) {
		got = caller.Caller{}
		r := httptest.NewRequest("POST", "/mcp", nil)
		if key != "" {
			r.Header.Set(PlatformKeyHeader, key)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	allowed := rs.sign(t, claims("kyzmat-ai", "roles", []any{map[string]any{"system_id": 179, "role_id": 1}}), "")
	notAllowed := rs.sign(t, claims("kyzmat-ai", "roles", []any{map[string]any{"system_id": 179, "role_id": 2}}), "")

	if code, _ := do("platform-key", allowed); code != 200 || got.User == nil || got.User.Roles[0] != "1" || got.Client.ID != "kyzmat" || !got.CanCall() {
		t.Fatalf("вход: %d %+v", code, got)
	}
	if code, _ := do("platform-key", notAllowed); code != 200 || got.Denied != apierr.ReasonRoleNotAllowed || got.CanCall() {
		t.Fatalf("не допущен — не 401: %d %+v", code, got)
	}
	if code, _ := do("", "platform-key"); code != 200 || !got.DiscoveryOnly || got.Client.ID != "kyzmat" {
		t.Fatalf("платформа без человека: %d %+v", code, got)
	}
	if code, _ := do("old-key", ""); code != 200 || !got.DiscoveryOnly {
		t.Fatalf("старый ключ при ротации: %d", code)
	}
	code, body := do("", allowed)
	if code != 401 || reasonOf2(body) != apierr.ReasonClientKeyInvalid {
		t.Fatalf("JWT в обход платформы: %d %v", code, body)
	}
	if code, body := do("wrong", allowed); code != 401 || reasonOf2(body) != apierr.ReasonClientKeyInvalid {
		t.Fatalf("неверный ключ: %d %v", code, body)
	}
	if code, body := do("platform-key", "garbage"); code != 401 || reasonOf2(body) != apierr.ReasonTokenInvalid {
		t.Fatalf("испорченный токен: %d %v", code, body)
	}
	// JWKS недоступен — 500, а не 401
	g.User.(*JWTUser).Issuers[0].Keys = &JWKS{URL: "http://127.0.0.1:1/x"}
	if code, _ := do("platform-key", allowed); code != 500 {
		t.Fatalf("ключи недоступны: %d", code)
	}
}

func reasonOf2(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	d, _ := e["data"].(map[string]any)
	r, _ := d["reason"].(string)
	return r
}

func TestPassthrough(t *testing.T) {
	var calls atomic.Int32
	cur := now
	p := &Passthrough{Verify: VerifyMe, Now: func() time.Time { return cur }, Me: func(_ context.Context, token string) (*caller.User, error) {
		calls.Add(1)
		switch token {
		case "good":
			return &caller.User{ID: "7", Name: "Айгуль"}, nil
		case "down":
			return nil, errors.New("connection refused")
		}
		return nil, apierr.New(apierr.Unauthenticated, apierr.ReasonTokenInvalid, "нет")
	}}
	g := &Guard{User: p}
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	do := func(tok string) int {
		r := httptest.NewRequest("POST", "/mcp", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if do("good") != 200 || do("good") != 200 || calls.Load() != 1 {
		t.Fatalf("кэш /me: %d", calls.Load())
	}
	cur = cur.Add(2 * time.Minute)
	do("good")
	if calls.Load() != 2 {
		t.Fatal("кэш истёк")
	}
	if do("bad") != 401 || do("down") != 500 {
		t.Fatal("401 — токен не принят, 500 — система недоступна")
	}
	exp := &Passthrough{Verify: VerifyExp, Now: func() time.Time { return now }}
	rs, _, _ := keys(t)
	if _, _, err := exp.Authenticate(context.Background(), rs.sign(t, claims("sys", "exp", now.Add(-time.Hour).Unix()), "")); reasonOf(err) != apierr.ReasonTokenExpired {
		t.Fatalf("exp: %v", err)
	}
}

func TestCombinations(t *testing.T) {
	bad := []Combination{
		{ClientRequired: true, User: "jwt", System: SystemForward},
		{ClientRequired: true, User: "passthrough", System: SystemService},
		{ClientRequired: true, User: "passthrough", System: SystemOnBehalf},
		{User: "none", System: SystemService, AllPublic: true},
		{ClientRequired: true, User: "none", System: SystemService},
		{ClientRequired: true, User: "passthrough"},
	}
	for _, c := range bad {
		if c.Check() == nil {
			t.Errorf("пропущено опасное: %+v", c)
		}
	}
	good := []Combination{
		{User: "passthrough", System: SystemForward},
		{ClientRequired: true, User: "jwt", System: SystemOnBehalf},
		{ClientRequired: true, User: "jwt", System: SystemService},
		{User: "none", System: SystemNone},
		{ClientRequired: true, User: "none", System: SystemService, AllPublic: true},
		{ClientRequired: true, User: "jwt"},
	}
	for _, c := range good {
		if err := c.Check(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if !strings.Contains((&Issuers{{Name: "x", Iss: "x", Keys: StaticKeys{}, Algs: []string{"HS256"}}}).Validate().Error(), "HS256") {
		t.Error("HS256 у издателя запрещён")
	}
}
