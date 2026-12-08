// Package setup — настройки Agent API из переменных окружения: вход по трём осям, издатели, ключи платформ,
// доступ к системе, подтверждение записи. Ошибки настройки ловятся при запуске, а не на первом запросе.
//
// Переменные — в README шаблона и в .env.example. AUTH_MODE — короткая запись частых сочетаний, оси
// (CLIENT_AUTH, USER_AUTH, UPSTREAM_AUTH) можно задать и явно — они главнее.
package setup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// Getenv — os.Getenv или подмена в тестах.
type Getenv func(string) string

// Settings — разобранные настройки.
type Settings struct {
	Production bool

	ClientAuth   string // none, static, multi
	ClientKeys   auth.ClientKeys
	ClientOption bool // ключ клиента необязателен (user_token без REQUIRE_PLATFORM_KEY)

	UserAuth          string // none, passthrough, jwt
	PassthroughVerify auth.Verify
	Issuers           auth.Issuers
	UserLinked        bool // USER_MODE=linked

	UpstreamAuth  auth.System // none, forward, service, on_behalf; "" — самостоятельный сервер
	SystemURL     string
	SystemToken   string
	SystemTimeout time.Duration
	ActingHeader  string

	Confirmation  action.Mode
	Audience      string
	ConsentVerify string // issuer, system
	RedisURL      string

	CursorSecret   []byte
	ResponseBudget int

	AllowInsecureAuth         bool
	AllowInsecureConfirmation bool
}

// Kind — прокси (ходит в API системы) или самостоятельный сервер (своя база).
type Kind int

const (
	Proxy Kind = iota
	Standalone
)

// Load читает окружение.
func Load(get Getenv, kind Kind) (*Settings, error) {
	s := &Settings{
		Production:                strings.EqualFold(get("ENV"), "production"),
		AllowInsecureAuth:         isTrue(get("ALLOW_INSECURE_AUTH")),
		AllowInsecureConfirmation: isTrue(get("ALLOW_INSECURE_CONFIRMATION")),
		SystemURL:                 strings.TrimRight(get("SYSTEM_URL"), "/"),
		SystemToken:               get("SYSTEM_TOKEN"),
		ActingHeader:              get("ACTING_USER_HEADER"),
		Audience:                  get("SERVER_AUDIENCE"),
		ConsentVerify:             or(get("CONSENT_VERIFY"), "issuer"),
		RedisURL:                  get("REDIS_URL"),
		CursorSecret:              []byte(get("CURSOR_SECRET")),
		UserLinked:                get("USER_MODE") == "linked",
		PassthroughVerify:         auth.Verify(or(get("PASSTHROUGH_VERIFY"), string(auth.VerifyMe))),
		SystemTimeout:             15 * time.Second,
	}
	var err error
	if v := get("SYSTEM_TIMEOUT"); v != "" {
		if s.SystemTimeout, err = time.ParseDuration(v); err != nil {
			return nil, fmt.Errorf("SYSTEM_TIMEOUT=%q: длительность вида 15s", v)
		}
	}
	if v := get("RESPONSE_BUDGET"); v != "" {
		if s.ResponseBudget, err = strconv.Atoi(v); err != nil || s.ResponseBudget < 500 {
			return nil, fmt.Errorf("RESPONSE_BUDGET=%q: число символов, не меньше 500", v)
		}
	}

	// сокращения AUTH_MODE (как в нынешнем шаблоне)
	mode := get("AUTH_MODE")
	platformKey := or(get("PLATFORM_KEY"), get("SERVICE_TOKEN"))
	switch mode {
	case "", "axes":
	case "user_token":
		s.ClientAuth, s.UserAuth, s.UpstreamAuth = "static", "passthrough", auth.SystemForward
		if platformKey == "" {
			s.ClientAuth = "none"
		} else if !isTrue(get("REQUIRE_PLATFORM_KEY")) {
			s.ClientOption = true
		}
	case "service_token":
		s.ClientAuth, s.UserAuth, s.UpstreamAuth = "static", "none", auth.SystemService
	case "none":
		s.ClientAuth, s.UserAuth, s.UpstreamAuth = "none", "none", auth.SystemNone
	default:
		return nil, fmt.Errorf("AUTH_MODE=%q: user_token, service_token, none или оси CLIENT_AUTH/USER_AUTH/UPSTREAM_AUTH", mode)
	}
	if v := get("CLIENT_AUTH"); v != "" {
		s.ClientAuth, s.ClientOption = v, false
	}
	if v := get("USER_AUTH"); v != "" {
		s.UserAuth = v
	}
	if v := get("UPSTREAM_AUTH"); v != "" {
		s.UpstreamAuth = auth.System(v)
	}
	s.ClientAuth, s.UserAuth = or(s.ClientAuth, "none"), or(s.UserAuth, "none")
	if kind == Standalone {
		if s.UpstreamAuth != "" && get("UPSTREAM_AUTH") != "" {
			return nil, errors.New("UPSTREAM_AUTH — только у прокси: самостоятельный сервер в систему не ходит")
		}
		s.UpstreamAuth = ""
	} else if s.UpstreamAuth == "" {
		s.UpstreamAuth = auth.SystemNone
	}

	// клиент
	switch s.ClientAuth {
	case "none":
	case "static":
		if platformKey == "" {
			return nil, errors.New("CLIENT_AUTH=static: задайте PLATFORM_KEY (или SERVICE_TOKEN)")
		}
		s.ClientKeys = auth.ClientKeys{{ID: "platform", Name: or(get("PLATFORM_NAME"), "platform"), Key: platformKey}}
	case "multi":
		for i := 0; i < 100; i++ {
			key := get(fmt.Sprintf("PLATFORM_%d_KEY", i))
			if key == "" {
				continue
			}
			name := or(get(fmt.Sprintf("PLATFORM_%d_NAME", i)), fmt.Sprintf("platform_%d", i))
			s.ClientKeys = append(s.ClientKeys, auth.ClientKey{ID: name, Name: name, Key: key})
		}
		if len(s.ClientKeys) == 0 {
			return nil, errors.New("CLIENT_AUTH=multi: нет ни одного PLATFORM_N_KEY")
		}
	default:
		return nil, fmt.Errorf("CLIENT_AUTH=%q: none, static или multi (store — в коде: auth.StoreKeys)", s.ClientAuth)
	}
	for _, k := range s.ClientKeys {
		if len(k.Key) < 32 && s.Production {
			return nil, fmt.Errorf("ключ платформы %q короче 32 символов: сгенерируйте openssl rand -hex 32", k.Name)
		}
	}

	// человек
	switch s.UserAuth {
	case "none", "passthrough":
	case "jwt":
		if s.Issuers, err = loadIssuers(get); err != nil {
			return nil, err
		}
		if len(s.Issuers) == 0 {
			return nil, errors.New("USER_AUTH=jwt: нет ни одного ISSUER_N_ISS")
		}
	default:
		return nil, fmt.Errorf("USER_AUTH=%q: none, passthrough или jwt", s.UserAuth)
	}
	switch s.PassthroughVerify {
	case auth.VerifyMe, auth.VerifyExp, auth.VerifyNone:
	default:
		return nil, fmt.Errorf("PASSTHROUGH_VERIFY=%q: me, exp или none", s.PassthroughVerify)
	}
	if s.UserAuth != "jwt" {
		// издатели могут быть нужны и без входа по JWT — для согласий (ISSUER_N_CONSENT)
		if s.Issuers, err = loadIssuers(get); err != nil {
			return nil, err
		}
	}

	// система
	if kind == Proxy {
		switch s.UpstreamAuth {
		case auth.SystemNone, auth.SystemForward:
		case auth.SystemService, auth.SystemOnBehalf:
			if s.SystemToken == "" {
				return nil, fmt.Errorf("UPSTREAM_AUTH=%s: задайте SYSTEM_TOKEN", s.UpstreamAuth)
			}
		default:
			return nil, fmt.Errorf("UPSTREAM_AUTH=%q: none, forward, service или on_behalf", s.UpstreamAuth)
		}
		if s.SystemURL == "" {
			return nil, errors.New("SYSTEM_URL не задан: адрес API вашей системы")
		}
	}

	// подтверждение
	s.Confirmation = action.Mode(or(get("CONFIRMATION"), string(action.Signed)))
	switch s.ConsentVerify {
	case "issuer", "system":
	default:
		return nil, fmt.Errorf("CONSENT_VERIFY=%q: issuer или system", s.ConsentVerify)
	}
	if s.Production && len(s.CursorSecret) < 32 {
		return nil, errors.New("ENV=production: задайте CURSOR_SECRET (32+ символа, общий для всех копий сервера)")
	}
	return s, nil
}

// loadIssuers — ISSUER_N_*.
func loadIssuers(get Getenv) (auth.Issuers, error) {
	var out auth.Issuers
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("ISSUER_%d_", i)
		iss := get(p + "ISS")
		if iss == "" {
			continue
		}
		is := &auth.Issuer{Name: or(get(p+"NAME"), iss), Iss: iss, Audience: get(p + "AUDIENCE"),
			SubjectClaim: get(p + "SUBJECT_CLAIM"), Consent: isTrue(get(p + "CONSENT"))}
		if algs := get(p + "ALGS"); algs != "" {
			is.Algs = list(algs)
		}
		switch {
		case get(p+"JWKS_URL") != "":
			is.Keys = &auth.JWKS{URL: get(p + "JWKS_URL"), HTTP: &http.Client{Timeout: 10 * time.Second}}
		case get(p+"PUBLIC_KEY") != "":
			pemText := strings.ReplaceAll(get(p+"PUBLIC_KEY"), `\n`, "\n")
			k, err := auth.ParsePEM(pemText)
			if err != nil {
				return nil, fmt.Errorf("%sPUBLIC_KEY: %w", p, err)
			}
			is.Keys = auth.StaticKeys{"": k}
		}
		roles := get(p + "ROLES")
		switch {
		case roles == "":
		case roles == "kyzmat":
			sys, allowed := get("SYSTEM_ID"), list(get("ALLOWED_ROLES"))
			if _, err := strconv.ParseUint(sys, 10, 64); err != nil {
				return nil, fmt.Errorf("%sROLES=kyzmat: SYSTEM_ID=%q — id вашей системы в Infocom ID, число", p, sys)
			}
			if len(allowed) == 0 {
				return nil, fmt.Errorf("%sROLES=kyzmat: ALLOWED_ROLES пуст — id ролей через запятую или *", p)
			}
			super := get("KYZMAT_SUPER_R_ID")
			if _, err := strconv.ParseUint(super, 10, 64); super != "" && err != nil {
				return nil, fmt.Errorf("KYZMAT_SUPER_R_ID=%q — id суперроли Kyzmat AI (role в токене), число", super)
			}
			is.Roles = auth.KyzmatRoles{SystemID: sys, Allowed: allowed, Super: super}
		case strings.HasPrefix(roles, "claim:"):
			is.Roles = auth.ClaimRoles{Path: strings.TrimPrefix(roles, "claim:"), Allowed: list(get(p + "ALLOWED_ROLES"))}
		default:
			return nil, fmt.Errorf("%sROLES=%q: kyzmat или claim:<путь>", p, roles)
		}
		out = append(out, is)
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

// Check — сочетание безопасно (иначе сервер не стартует). allPublic — все сущности открытые.
func (s *Settings) Check(allPublic, hasCommands bool) error {
	sys := s.UpstreamAuth
	combo := auth.Combination{ClientRequired: s.ClientAuth != "none" && !s.ClientOption, User: s.UserAuth, System: sys, AllPublic: allPublic}
	if err := combo.Check(); err != nil {
		if s.Production || !s.AllowInsecureAuth {
			return fmt.Errorf("опасная настройка входа: %w (ALLOW_INSECURE_AUTH=true — только для разработки)", err)
		}
	}
	if s.Production && s.AllowInsecureAuth {
		return errors.New("ALLOW_INSECURE_AUTH запрещён при ENV=production")
	}
	if hasCommands && s.Confirmation != action.Disabled {
		if s.Production && s.RedisURL == "" {
			return errors.New("ENV=production и есть команды: задайте REDIS_URL (ожидающие действия должны видеть все копии сервера)")
		}
		if s.Confirmation == action.Signed && s.ConsentVerify == "issuer" && !s.hasConsentIssuer() {
			return errors.New("CONFIRMATION=signed: нужен издатель с ISSUER_N_CONSENT=true (или CONSENT_VERIFY=system, или CONFIRMATION=challenge для разработки)")
		}
	}
	return nil
}

func (s *Settings) hasConsentIssuer() bool {
	for _, i := range s.Issuers {
		if i.Consent {
			return true
		}
	}
	return false
}

// Client — стратегия ключа клиента.
func (s *Settings) Client() auth.ClientAuth {
	if s.ClientAuth == "none" || len(s.ClientKeys) == 0 {
		return auth.NoClient{}
	}
	if s.ClientOption {
		return auth.Optional{ClientAuth: s.ClientKeys}
	}
	return s.ClientKeys
}

// Upstream — клиент API системы со стратегией доступа.
func (s *Settings) Upstream() *upstream.Client {
	var a upstream.Auth = upstream.None{}
	switch s.UpstreamAuth {
	case auth.SystemForward:
		a = upstream.Forward{}
	case auth.SystemService:
		a = upstream.Service{Token: s.SystemToken}
	case auth.SystemOnBehalf:
		a = upstream.OnBehalf{Token: s.SystemToken, ActingHeader: s.ActingHeader}
	}
	return &upstream.Client{BaseURL: s.SystemURL, Auth: a, Timeout: s.SystemTimeout}
}

// Guard — вход. me — проверка сквозного токена (GET /me системы); linked — поиск человека по sub (USER_MODE=linked).
func (s *Settings) Guard(me auth.MeFunc, linked auth.UserFinder) (*auth.Guard, error) {
	g := &auth.Guard{Client: s.Client()}
	switch s.UserAuth {
	case "none":
		g.User = auth.NoUser{}
	case "passthrough":
		if s.PassthroughVerify == auth.VerifyMe && me == nil {
			return nil, errors.New("PASSTHROUGH_VERIFY=me: нужна проверка /me системы")
		}
		g.User = &auth.Passthrough{Verify: s.PassthroughVerify, Me: me}
	case "jwt":
		u := &auth.JWTUser{Issuers: s.Issuers}
		if s.UserLinked {
			if linked == nil {
				return nil, errors.New("USER_MODE=linked: нужен поиск человека в системе по ПИН")
			}
			u.Linked = linked
		}
		g.User = u
	}
	return g, nil
}

// Store — хранилище подтверждений: Redis по REDIS_URL, иначе в памяти (одна копия сервера).
func (s *Settings) Store(ctx context.Context) (action.Store, func() error, error) {
	if s.RedisURL == "" {
		return action.NewMemoryStore(), func() error { return nil }, nil
	}
	opt, err := redis.ParseURL(s.RedisURL)
	if err != nil {
		return nil, nil, fmt.Errorf("REDIS_URL: %w", err)
	}
	cl := redis.NewClient(opt)
	if err := cl.Ping(ctx).Err(); err != nil {
		_ = cl.Close()
		return nil, nil, fmt.Errorf("Redis недоступен: %w", err)
	}
	return &action.RedisStore{Client: cl}, cl.Close, nil
}

// Gate — шлюз подтверждений. sys — клиент системы (для CONSENT_VERIFY=system).
func (s *Settings) Gate(store action.Store, sys *upstream.Client) (*action.Gate, error) {
	g := &action.Gate{Store: store, Mode: s.Confirmation, Audience: s.Audience}
	if s.Confirmation == action.Signed {
		switch s.ConsentVerify {
		case "system":
			if sys == nil {
				return nil, errors.New("CONSENT_VERIFY=system — только у прокси")
			}
			g.Verifier = action.SystemConsent{Client: sys}
		default:
			if s.hasConsentIssuer() {
				g.Verifier = action.IssuerConsent{Issuers: s.Issuers}
			}
		}
	}
	return g, g.Check(s.Production, s.AllowInsecureConfirmation)
}

func isTrue(v string) bool { return v == "true" || v == "1" || v == "yes" }

func or(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return strings.TrimSpace(v)
}

func list(v string) []string {
	var out []string
	for p := range strings.SplitSeq(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
