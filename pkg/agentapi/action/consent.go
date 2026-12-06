package action

import (
	"context"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// Consent — согласие человека после проверки подписи.
type Consent struct {
	Issuer    string
	Subject   string
	Audience  []string
	ActionID  string
	Challenge string
	ArgsHash  string
	Decision  string
	JTI       string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// ConsentVerifier проверяет подпись согласия. Ошибка *apierr.Error — согласие не принято (CONSENT_INVALID);
// другая — проверка недоступна.
type ConsentVerifier interface {
	Verify(ctx context.Context, c caller.Caller, token string) (*Consent, error)
}

// IssuerConsent — согласие подписал доверенный издатель с Consent (сторонний чат, Kyzmat AI) или
// сама система своим ключом (CONSENT_VERIFY=issuer).
type IssuerConsent struct {
	Issuers auth.Issuers
	Now     func() time.Time
}

// Verify реализует ConsentVerifier.
func (v IssuerConsent) Verify(ctx context.Context, _ caller.Caller, token string) (*Consent, error) {
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	res, err := v.Issuers.Verify(ctx, token, auth.Consent, now)
	if err != nil {
		if ae, ok := err.(*apierr.Error); ok {
			return nil, consentInvalid(ae.Message)
		}
		return nil, err
	}
	c := fromClaims(res.Claims)
	c.Issuer, c.Subject = res.Issuer.Name, res.Subject
	return c, nil
}

func fromClaims(m jwt.MapClaims) *Consent {
	s := func(k string) string { v, _ := m[k].(string); return v }
	c := &Consent{ActionID: s("action_id"), Challenge: s("challenge"), ArgsHash: s("args_hash"), Decision: s("decision"),
		JTI: s("jti"), Subject: s("sub")}
	c.Audience, _ = m.GetAudience()
	if t, err := m.GetIssuedAt(); err == nil && t != nil {
		c.IssuedAt = t.Time
	}
	if t, err := m.GetExpirationTime(); err == nil && t != nil {
		c.ExpiresAt = t.Time
	}
	return c
}

// SystemConsent — согласие подписала сама система (чат встроен в неё), проверяет тоже она:
// POST {SYSTEM_URL}/consents/verify {"consent": "<jwt>"} → {"valid": true, "sub", "aud", "action_id",
// "challenge", "args_hash", "decision", "jti", "iat", "exp"}. Токен человека уходит по стратегии клиента.
type SystemConsent struct {
	Client *upstream.Client
	// Path — пусто: consents/verify.
	Path string
}

// Verify реализует ConsentVerifier.
func (v SystemConsent) Verify(ctx context.Context, c caller.Caller, token string) (*Consent, error) {
	path := v.Path
	if path == "" {
		path = "consents/verify"
	}
	res, err := v.Client.Do(ctx, c, upstream.Request{Method: http.MethodPost, Path: path, Body: map[string]string{"consent": token}})
	if err != nil {
		if ae := apierr.As(err); ae.Code == apierr.InvalidArgument || ae.Code == apierr.PermissionDenied || ae.Code == apierr.FailedPrecondition {
			return nil, consentInvalid("Система не подтвердила согласие.")
		}
		return nil, err
	}
	var m jwt.MapClaims
	if err := res.JSON(&m); err != nil {
		return nil, err
	}
	if valid, _ := m["valid"].(bool); !valid {
		return nil, consentInvalid("Система не подтвердила согласие.")
	}
	return fromClaims(m), nil
}

func consentInvalid(msg string) *apierr.Error {
	return apierr.New(apierr.PermissionDenied, apierr.ReasonConsentInvalid, "Согласие не принято: "+msg).
		WithRetry(false, 0).WithHint("Не повторяйте вызов: действие нужно подтвердить заново в интерфейсе.")
}
