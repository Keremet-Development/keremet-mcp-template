package upstream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// Auth — как сервер ходит в систему (ось «Система» в auth.md).
type Auth interface {
	// Apply ставит заголовки доступа. Ошибка — вызов в систему не делается.
	Apply(r *http.Request, c caller.Caller) error
	// UserToken — в систему уходит токен человека (тогда 401 системы — «войдите заново»).
	UserToken() bool
}

// None — ничего не передаётся: открытые данные или система закрыта сетью.
type None struct{}

func (None) Apply(*http.Request, caller.Caller) error { return nil }
func (None) UserToken() bool                          { return false }

// Forward — токен человека как пришёл. Права целиком у системы.
type Forward struct{}

func (Forward) Apply(r *http.Request, c caller.Caller) error {
	if c.Token == "" {
		return apierr.New(apierr.Unauthenticated, apierr.ReasonTokenMissing, "Нужен вход в систему.").WithRetry(false, 0)
	}
	r.Header.Set("Authorization", bearer(c.Token))
	return nil
}
func (Forward) UserToken() bool { return true }

// Service — служебный ключ сервера. Права целиком на сервере: у сущностей обязаны быть RowPolicy.
type Service struct {
	Token string
	// Header — куда класть ключ; пусто — Authorization: Bearer.
	Header string
}

func (s Service) Apply(r *http.Request, _ caller.Caller) error {
	if s.Header != "" {
		r.Header.Set(s.Header, s.Token)
	} else {
		r.Header.Set("Authorization", bearer(s.Token))
	}
	return nil
}
func (Service) UserToken() bool { return false }

// OnBehalf — служебный ключ и id человека: система доверяет серверу и применяет права человека.
type OnBehalf struct {
	Token string
	// ActingHeader — заголовок с id человека; пусто — X-Acting-User.
	ActingHeader string
	// Subject — что передавать; nil — Caller.UserID(), а если пусто — Subject().
	Subject func(caller.Caller) string
}

func (o OnBehalf) Apply(r *http.Request, c caller.Caller) error {
	who := ""
	if o.Subject != nil {
		who = o.Subject(c)
	} else if who = c.UserID(); who == "" {
		who = c.Subject()
	}
	if who == "" {
		return apierr.New(apierr.Unauthenticated, apierr.ReasonTokenMissing, "Нужен вход: действие выполняется от имени человека.").
			WithRetry(false, 0)
	}
	h := o.ActingHeader
	if h == "" {
		h = "X-Acting-User"
	}
	r.Header.Set("Authorization", bearer(o.Token))
	r.Header.Set(h, who)
	return nil
}
func (OnBehalf) UserToken() bool { return false }

func bearer(token string) string {
	if strings.HasPrefix(strings.ToLower(token), "bearer ") {
		return token
	}
	return "Bearer " + token
}

// --- заголовки входящего запроса, которые идут дальше ---

// Inbound — что из входящего запроса пересылается системе (auth.md, раздел 5).
type Inbound struct {
	RequestID      string
	Traceparent    string
	AcceptLanguage string
}

type inboundKey struct{}

// WithInbound кладёт заголовки входящего запроса в контекст (делает middleware сервера).
func WithInbound(ctx context.Context, in Inbound) context.Context {
	return context.WithValue(ctx, inboundKey{}, in)
}

// InboundFrom — из контекста; нет — пусто.
func InboundFrom(ctx context.Context) Inbound {
	in, _ := ctx.Value(inboundKey{}).(Inbound)
	return in
}

// InboundFromRequest — только безопасные заголовки (не ключ клиента, не cookie, не hop-by-hop).
func InboundFromRequest(r *http.Request) Inbound {
	in := Inbound{
		RequestID:      r.Header.Get("X-Request-Id"),
		Traceparent:    r.Header.Get("Traceparent"),
		AcceptLanguage: r.Header.Get("Accept-Language"),
	}
	if in.RequestID == "" || len(in.RequestID) > 128 {
		in.RequestID = NewRequestID()
	}
	return in
}

// NewRequestID — случайный id запроса.
func NewRequestID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
