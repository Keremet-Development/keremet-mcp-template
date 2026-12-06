// Package system — API вашей системы для прокси: клиент со стратегией доступа (UPSTREAM_AUTH) и проверка
// сквозного токена (GET /me).
//
// ЗАГЛУШКА: адрес /me и поля ответа придуманы для примера. Замените их на настоящие.
package system

import (
	"context"

	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// Module даёт *Client.
var Module = fx.Module("system", fx.Provide(New))

// Client ходит в API системы.
type Client struct {
	*upstream.Client
	// me — тот же адрес, но всегда с токеном человека: /me проверяет именно его.
	me *upstream.Client
}

// New создаёт клиент по настройкам.
func New(cfg *config.Config) *Client {
	c := cfg.Agent.Upstream()
	me := *c
	me.Auth = upstream.Forward{}
	return &Client{Client: c, me: &me}
}

// meResponse — ответ GET /me. ПОМЕНЯЙТЕ под свою систему.
type meResponse struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Department string   `json:"department"`
	Email      string   `json:"email"`
	Roles      []string `json:"roles"`
}

// Me — человек по сквозному токену. 401/403 системы — UNAUTHENTICATED (ответ 401 эндпоинта),
// недоступность — другая ошибка (500).
func (c *Client) Me(ctx context.Context, token string) (*caller.User, error) {
	var me meResponse
	err := c.me.Get(ctx, caller.Caller{Token: token}, "me", nil, &me)
	if ae := apierr.As(err); err != nil && (ae.Code == apierr.Unauthenticated || ae.Code == apierr.PermissionDenied) {
		return nil, apierr.New(apierr.Unauthenticated, apierr.ReasonTokenInvalid, "Система не приняла токен.").WithRetry(false, 0)
	}
	if err != nil {
		return nil, err
	}
	return &caller.User{ID: me.ID, Name: me.Name, Roles: me.Roles,
		Attrs: map[string]any{"department": me.Department, "email": me.Email}}, nil
}
