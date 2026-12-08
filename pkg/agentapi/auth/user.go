package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// UserAuth — ось «Человек»: кто спрашивает. Ошибка *apierr.Error UNAUTHENTICATED — 401; другая — 500.
type UserAuth interface {
	// Authenticate — человек по токену. Caller.Denied — вошёл, но не допущен.
	Authenticate(ctx context.Context, token string) (*caller.User, string, error)
	// Kind — none, passthrough, jwt (для проверки сочетаний).
	Kind() string
}

// NoUser — человека нет: открытые данные.
type NoUser struct{}

func (NoUser) Authenticate(context.Context, string) (*caller.User, string, error) {
	return nil, "", nil
}
func (NoUser) Kind() string { return "none" }

// MeFunc — человек по сквозному токену из самой системы (GET {SYSTEM_URL}/me). 401/403 системы —
// *apierr.Error UNAUTHENTICATED; недоступность — любая другая ошибка.
type MeFunc func(ctx context.Context, token string) (*caller.User, error)

// Verify — как проверять сквозной токен (PASSTHROUGH_VERIFY).
type Verify string

const (
	VerifyMe   Verify = "me"
	VerifyExp  Verify = "exp"
	VerifyNone Verify = "none"
)

// Passthrough — токен самой системы: пересылается как есть, права у системы.
type Passthrough struct {
	Verify Verify
	Me     MeFunc
	// CacheTTL — кэш /me по хэшу токена; 0 — минута, отрицательный — без кэша.
	CacheTTL time.Duration
	Now      func() time.Time

	mu    sync.Mutex
	cache map[[32]byte]cached
}

type cached struct {
	user *caller.User
	at   time.Time
}

func (*Passthrough) Kind() string { return "passthrough" }

// Authenticate реализует UserAuth.
func (p *Passthrough) Authenticate(ctx context.Context, token string) (*caller.User, string, error) {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	switch p.Verify {
	case VerifyNone:
		return &caller.User{}, "", nil
	case VerifyExp:
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
			return nil, "", invalid("Токен испорчен.")
		}
		exp, err := claims.GetExpirationTime()
		if err == nil && exp != nil && now.After(exp.Add(Leeway)) {
			return nil, "", apierr.New(apierr.Unauthenticated, apierr.ReasonTokenExpired, "Срок токена истёк.").WithRetry(false, 0)
		}
		sub, _ := claims.GetSubject()
		return &caller.User{Subject: sub}, "", nil
	}
	if p.Me == nil {
		return nil, "", errors.New("auth: PASSTHROUGH_VERIFY=me без проверки /me")
	}
	ttl := p.CacheTTL
	if ttl == 0 {
		ttl = time.Minute
	}
	key := sha256.Sum256([]byte(token))
	if ttl > 0 {
		p.mu.Lock()
		c, ok := p.cache[key]
		p.mu.Unlock()
		if ok && now.Sub(c.at) < ttl {
			return c.user, "", nil
		}
	}
	u, err := p.Me(ctx, token)
	if err != nil {
		return nil, "", err
	}
	if ttl > 0 {
		p.mu.Lock()
		if p.cache == nil || len(p.cache) > 10000 {
			p.cache = map[[32]byte]cached{}
		}
		p.cache[key] = cached{u, now}
		p.mu.Unlock()
	}
	return u, "", nil
}

// UserFinder — человек в нашей системе по sub (USER_MODE=linked). nil без ошибки — нет такого.
type UserFinder func(ctx context.Context, subject string) (*caller.User, error)

// JWTUser — токен другой системы, которой мы доверяем (ISSUER_N_*).
type JWTUser struct {
	Issuers Issuers
	// Linked — искать человека в системе по sub; nil — не искать.
	Linked UserFinder
	Now    func() time.Time
}

func (*JWTUser) Kind() string { return "jwt" }

// Authenticate реализует UserAuth.
func (j *JWTUser) Authenticate(ctx context.Context, token string) (*caller.User, string, error) {
	now := time.Now()
	if j.Now != nil {
		now = j.Now()
	}
	v, err := j.Issuers.Verify(ctx, token, Login, now)
	if err != nil {
		return nil, "", err
	}
	u := &caller.User{ID: v.Subject, Subject: v.Subject, Issuer: v.Issuer.Name, Attrs: map[string]any{}}
	if name, ok := v.Claims["name"].(string); ok {
		u.Name = name
	}
	if s, ok := v.Issuer.Roles.(SuperChecker); ok && s.IsSuper(v.Claims) {
		// суперроль клиента: roles не проверяются, учётка в системе не обязательна
		u.Super = true
	} else if v.Issuer.Roles != nil {
		roles, ok := v.Issuer.Roles.Roles(v.Claims)
		if !ok {
			return u, apierr.ReasonRoleNotAllowed, nil
		}
		u.Roles = roles
	}
	if j.Linked != nil {
		found, err := j.Linked(ctx, v.Subject)
		if err != nil {
			return nil, "", err
		}
		if found == nil && u.Super {
			return u, "", nil
		}
		if found == nil {
			return u, apierr.ReasonUserNotFound, nil
		}
		u.ID = found.ID
		if found.Name != "" {
			u.Name = found.Name
		}
		u.Roles = append(u.Roles, found.Roles...)
		maps.Copy(u.Attrs, found.Attrs)
	}
	return u, "", nil
}
