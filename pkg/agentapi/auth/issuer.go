package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
)

// ConsentType — typ согласия на запись (actions.md). Токен входа с ним не принимается и наоборот.
const ConsentType = "consent+jwt"

// Leeway — запас на расхождение часов.
const Leeway = 60 * time.Second

// Issuer — доверенный издатель токенов (ISSUER_N_*).
type Issuer struct {
	Name string
	// Iss — значение iss в токене.
	Iss  string
	Keys Keys
	// Audience — если издатель ставит aud: наше имя в нём обязательно.
	Audience string
	// Algs — разрешённые алгоритмы: RS256, ES256, EdDSA… Пусто — RS256. HS* и none нельзя никогда.
	Algs []string
	// SubjectClaim — где ПИН / id человека; пусто — sub.
	SubjectClaim string
	// Roles — роли человека в нашей системе; nil — без ролей.
	Roles RoleMapper
	// Consent — издатель может подписывать согласия на запись.
	Consent bool
}

// Purpose — зачем проверяется токен.
type Purpose int

const (
	// Login — вход человека: typ не consent+jwt.
	Login Purpose = iota
	// Consent — согласие: typ consent+jwt, издатель с Consent.
	Consent
)

// Verified — проверенный токен.
type Verified struct {
	Issuer  *Issuer
	Claims  jwt.MapClaims
	Subject string
}

// Issuers — список доверенных издателей.
type Issuers []*Issuer

// asymmetric — алгоритмы с открытым ключом. HMAC с открытым ключом (подмена алгоритма) и none — нет.
var asymmetric = map[string]bool{"RS256": true, "RS384": true, "RS512": true, "PS256": true, "PS384": true, "PS512": true,
	"ES256": true, "ES384": true, "ES512": true, "EdDSA": true}

// Validate — настройки издателей без ошибок.
func (is Issuers) Validate() error {
	seen := map[string]bool{}
	for _, i := range is {
		switch {
		case i.Iss == "":
			return fmt.Errorf("издатель %q: нет iss", i.Name)
		case seen[i.Iss]:
			return fmt.Errorf("издатель %q: iss %q повторяется", i.Name, i.Iss)
		case i.Keys == nil:
			return fmt.Errorf("издатель %q: нет ключей (JWKS_URL или PUBLIC_KEY)", i.Name)
		}
		seen[i.Iss] = true
		for _, a := range i.algs() {
			if !asymmetric[a] {
				return fmt.Errorf("издатель %q: алгоритм %q нельзя — только с открытым ключом (RS*, PS*, ES*, EdDSA)", i.Name, a)
			}
		}
	}
	return nil
}

func (i *Issuer) algs() []string {
	if len(i.Algs) == 0 {
		return []string{"RS256"}
	}
	return i.Algs
}

// ErrKeysUnavailable — ключи издателя недоступны: ответ 500, а не «токен не принят».
var ErrKeysUnavailable = errors.New("auth: ключи издателя недоступны")

// Verify проверяет токен: издатель по iss (до подписи — только чтобы выбрать ключи), подпись его ключами и
// алгоритмами, exp (обязателен), nbf, aud, typ. Ошибка — *apierr.Error (UNAUTHENTICATED) или ErrKeysUnavailable.
func (is Issuers) Verify(ctx context.Context, token string, purpose Purpose, now time.Time) (*Verified, error) {
	unverified, _, err := jwt.NewParser().ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		return nil, invalid("Токен испорчен.")
	}
	iss, _ := unverified.Claims.(jwt.MapClaims)["iss"].(string)
	var issuer *Issuer
	for _, i := range is {
		if i.Iss == iss {
			issuer = i
		}
	}
	if issuer == nil {
		return nil, apierr.Newf(apierr.Unauthenticated, apierr.ReasonIssuerUntrusted, "Издатель токена %q не в списке доверенных.", truncate(iss, 64)).
			WithRetry(false, 0)
	}
	if purpose == Consent && !issuer.Consent {
		return nil, apierr.Newf(apierr.PermissionDenied, apierr.ReasonConsentInvalid, "Издатель %q не подписывает согласия.", issuer.Name).
			WithRetry(false, 0)
	}

	var keyErr error
	opts := []jwt.ParserOption{
		jwt.WithValidMethods(issuer.algs()),
		jwt.WithIssuer(issuer.Iss),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(Leeway),
		jwt.WithTimeFunc(func() time.Time { return now }),
	}
	if issuer.Audience != "" {
		opts = append(opts, jwt.WithAudience(issuer.Audience))
	}
	parsed, err := jwt.NewParser(opts...).ParseWithClaims(token, jwt.MapClaims{}, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		k, err := issuer.Keys.Key(ctx, kid)
		if err != nil && !errors.Is(err, errUnknownKID) {
			keyErr = err
		}
		return k, err
	})
	if keyErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrKeysUnavailable, keyErr)
	}
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		return nil, apierr.New(apierr.Unauthenticated, apierr.ReasonTokenExpired, "Срок токена истёк.").WithRetry(false, 0)
	case err != nil:
		return nil, invalid("Токен не прошёл проверку.")
	}
	typ, _ := parsed.Header["typ"].(string)
	isConsent := strings.EqualFold(typ, ConsentType)
	if purpose == Login && isConsent {
		return nil, invalid("Это согласие на действие, а не вход.")
	}
	if purpose == Consent && !isConsent {
		return nil, apierr.New(apierr.PermissionDenied, apierr.ReasonConsentInvalid, "Это не согласие (typ не consent+jwt).").WithRetry(false, 0)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	subClaim := issuer.SubjectClaim
	if subClaim == "" {
		subClaim = "sub"
	}
	sub := claimString(claims[subClaim])
	if sub == "" {
		return nil, invalid("В токене нет человека (" + subClaim + ").")
	}
	return &Verified{Issuer: issuer, Claims: claims, Subject: sub}, nil
}

func invalid(msg string) *apierr.Error {
	return apierr.New(apierr.Unauthenticated, apierr.ReasonTokenInvalid, msg).WithRetry(false, 0)
}

func claimString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return json.Number(fmt.Sprint(int64(x))).String()
	case json.Number:
		return x.String()
	}
	return ""
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// --- роли ---

// RoleMapper — роли человека в нашей системе из токена издателя. ok=false — человек не допущен.
type RoleMapper interface {
	Roles(claims jwt.MapClaims) (roles []string, ok bool)
}

// RoleFunc — функция как RoleMapper.
type RoleFunc func(jwt.MapClaims) ([]string, bool)

// Roles реализует RoleMapper.
func (f RoleFunc) Roles(c jwt.MapClaims) ([]string, bool) { return f(c) }

// AnyRole в Allowed — любая роль (но роль нужна).
const AnyRole = "*"

// SuperChecker — RoleMapper, который знает суперроль клиента: с ней roles не проверяются.
type SuperChecker interface {
	IsSuper(claims jwt.MapClaims) bool
}

// KyzmatRoles — пресет Kyzmat AI: в roles ровно одна запись с нашим SystemID, её role_id — в Allowed.
// role и role_name токена — роль входа в сам Kyzmat AI; доступ к нашей системе даёт только одна из них —
// суперроль Super (KYZMAT_SUPER_R_ID): с ней roles не проверяются, даже пустой.
type KyzmatRoles struct {
	SystemID string
	Allowed  []string
	// Super — id суперроли Kyzmat AI (role токена); пусто — суперроли нет.
	Super string
}

// IsSuper реализует SuperChecker.
func (k KyzmatRoles) IsSuper(c jwt.MapClaims) bool {
	return k.Super != "" && idOf(c["role"]) == k.Super
}

// Roles реализует RoleMapper.
func (k KyzmatRoles) Roles(c jwt.MapClaims) ([]string, bool) {
	list, ok := c["roles"].([]any)
	if !ok {
		return nil, false
	}
	found, role := 0, ""
	for _, r := range list {
		m, ok := r.(map[string]any)
		if !ok || idOf(m["system_id"]) != k.SystemID || k.SystemID == "" {
			continue
		}
		found++
		role = idOf(m["role_id"])
	}
	if found != 1 || role == "" {
		return nil, false
	}
	if !slices.Contains(k.Allowed, AnyRole) && !slices.Contains(k.Allowed, role) {
		return nil, false
	}
	return []string{role}, true
}

// idOf — целый id числом или строкой.
func idOf(v any) string {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) && x >= 0 {
			return fmt.Sprint(int64(x))
		}
	case string:
		return strings.TrimSpace(x)
	}
	return ""
}

// ClaimRoles — роли из claim (строка или массив строк) по пути через точку ("realm_access.roles").
// Allowed — какие пускать (пусто — любые, AnyRole — любая, но хотя бы одна).
type ClaimRoles struct {
	Path    string
	Allowed []string
}

// Roles реализует RoleMapper.
func (r ClaimRoles) Roles(c jwt.MapClaims) ([]string, bool) {
	var v any = map[string]any(c)
	for part := range strings.SplitSeq(r.Path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, len(r.Allowed) == 0
		}
		v = m[part]
	}
	var roles []string
	switch x := v.(type) {
	case string:
		roles = []string{x}
	case []any:
		for _, s := range x {
			if str := claimString(s); str != "" {
				roles = append(roles, str)
			}
		}
	}
	if len(r.Allowed) == 0 {
		return roles, true
	}
	var kept []string
	for _, role := range roles {
		if slices.Contains(r.Allowed, AnyRole) || slices.Contains(r.Allowed, role) {
			kept = append(kept, role)
		}
	}
	return kept, len(kept) > 0
}
