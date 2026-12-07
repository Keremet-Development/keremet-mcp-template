// Package auth — вход: ключ клиента (платформы), человек (сквозной токен системы или JWT доверенного
// издателя), проверка опасных сочетаний с доступом к системе (auth.md). Результат — caller.Caller в контексте.
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// PlatformKeyHeader — ключ клиента рядом с токеном человека.
const PlatformKeyHeader = "X-Platform-Key"

// Guard проверяет каждый HTTP-запрос к MCP.
//
//  1. Ключ клиента — X-Platform-Key. Без человека он может прийти и в Authorization: Bearer — это
//     «платформа без человека»: список инструментов можно, вызовы — нет (DiscoveryOnly).
//  2. Клиент обязателен (Required) и не опознан — 401 CLIENT_KEY_INVALID.
//  3. Человек — по токену из Authorization. Нет токена: с клиентом — DiscoveryOnly, без — 401 TOKEN_MISSING.
//     Токен не принят — 401; проверка недоступна — 500; не допущен — запрос проходит с Caller.Denied.
type Guard struct {
	Client ClientAuth
	User   UserAuth
	Log    *slog.Logger
	// ResourceMetadata — адрес метаданных защищённого ресурса (RFC 9728) для WWW-Authenticate; пусто — нет.
	ResourceMetadata string
}

// Wrap оборачивает обработчик MCP.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := upstream.WithInbound(r.Context(), upstream.InboundFromRequest(r))
		// язык описаний инструментов — язык человека, его передаёт платформа (i18n)
		ctx = i18n.With(ctx, i18n.Parse(r.Header.Get("Accept-Language")))
		c, err := g.caller(r.WithContext(ctx))
		if err != nil {
			g.fail(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(caller.With(ctx, c)))
	})
}

func (g *Guard) clientAuth() ClientAuth {
	if g.Client == nil {
		return NoClient{}
	}
	return g.Client
}

func (g *Guard) userAuth() UserAuth {
	if g.User == nil {
		return NoUser{}
	}
	return g.User
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (g *Guard) caller(r *http.Request) (caller.Caller, error) {
	ctx := r.Context()
	ca, ua := g.clientAuth(), g.userAuth()
	token := bearerToken(r)
	var c caller.Caller

	key := r.Header.Get(PlatformKeyHeader)
	if key != "" {
		cl, err := ca.Identify(ctx, key)
		if err != nil {
			return c, err
		}
		if cl == nil && ca.Required() {
			return c, apierr.New(apierr.Unauthenticated, apierr.ReasonClientKeyInvalid, "Ключ клиента не принят.").WithRetry(false, 0)
		}
		c.Client = cl
	} else if token != "" {
		// ключ клиента в Authorization — платформа без человека
		cl, err := ca.Identify(ctx, token)
		if err != nil {
			return c, err
		}
		if cl != nil {
			c.Client, c.DiscoveryOnly = cl, ua.Kind() != "none"
			return c, nil
		}
	}
	if ca.Required() && c.Client == nil {
		return c, apierr.New(apierr.Unauthenticated, apierr.ReasonClientKeyInvalid,
			"Нужен ключ клиента ("+PlatformKeyHeader+"): запросы принимаются только через платформу.").WithRetry(false, 0)
	}

	if ua.Kind() == "none" {
		return c, nil
	}
	if token == "" {
		if c.Client != nil {
			c.DiscoveryOnly = true
			return c, nil
		}
		return c, apierr.New(apierr.Unauthenticated, apierr.ReasonTokenMissing, "Нужен вход (Authorization: Bearer).").WithRetry(false, 0)
	}
	u, denied, err := ua.Authenticate(ctx, token)
	if err != nil {
		return c, err
	}
	c.User, c.Token, c.Denied = u, token, denied
	return c, nil
}

// fail — 401 с объектом ошибки или 500 (проверка недоступна — это не «токен не принят»).
func (g *Guard) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apierr.Error
	status := http.StatusInternalServerError
	if errors.As(err, &ae) && (ae.Code == apierr.Unauthenticated || ae.Code == apierr.PermissionDenied) {
		status = ae.HTTPStatus()
	} else {
		if g.Log != nil {
			g.Log.ErrorContext(r.Context(), "проверка входа", slog.Any("error", err))
		}
		ae = apierr.New(apierr.Unavailable, apierr.ReasonUpstreamUnavailable, "Не удалось проверить вход: попробуйте позже.")
	}
	if status == http.StatusUnauthorized {
		v := `Bearer error="invalid_token"`
		if g.ResourceMetadata != "" {
			v += fmt.Sprintf(`, resource_metadata=%q`, g.ResourceMetadata)
		}
		w.Header().Set("WWW-Authenticate", v)
	}
	ae.RequestID = upstream.InboundFrom(r.Context()).RequestID
	WriteRPCError(w, status, ae)
}

// WriteRPCError — ответ JSON-RPC на уровне транспорта: объект ошибки — в error.data.
func WriteRPCError(w http.ResponseWriter, status int, ae *apierr.Error) {
	code := -32001 // не вошёл
	if status == http.StatusForbidden {
		code = -32003
	} else if status >= 500 {
		code = -32603
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": code, "message": ae.Message, "data": ae.Body()},
	})
}

// --- сочетания ---

// System — ось «Система» (только у прокси; у самостоятельного сервера — "").
type System string

const (
	SystemNone     System = "none"
	SystemForward  System = "forward"
	SystemService  System = "service"
	SystemOnBehalf System = "on_behalf"
)

// Combination — выбранные стратегии.
type Combination struct {
	ClientRequired bool
	User           string // none, passthrough, jwt
	System         System
	// AllPublic — все сущности открытые (для «клиент + служебный ключ без человека»).
	AllPublic bool
}

// Check — опасные сочетания (auth.md, раздел 4). Ошибка — сервер не стартует.
func (c Combination) Check() error {
	switch {
	case c.User == "jwt" && c.System == SystemForward:
		return errors.New("USER_AUTH=jwt с UPSTREAM_AUTH=forward: чужой токен системе не нужен и утекает в неё")
	case c.User == "passthrough" && (c.System == SystemService || c.System == SystemOnBehalf):
		return errors.New("USER_AUTH=passthrough с UPSTREAM_AUTH=service/on_behalf: непроверенный токен превратится в служебные права")
	case c.User == "passthrough" && c.System == "":
		return errors.New("USER_AUTH=passthrough только у прокси: самостоятельный сервер не может проверить токен чужой системы")
	case c.User == "none" && (c.System == SystemService || c.System == "") && !c.ClientRequired:
		return errors.New("без ключа клиента и без человека любой получает права сервера: задайте CLIENT_AUTH")
	case c.User == "none" && (c.System == SystemService || c.System == "") && !c.AllPublic:
		return errors.New("без человека доступны только открытые данные: пометьте сущности Public или включите USER_AUTH")
	case c.User == "none" && c.System == SystemForward:
		return errors.New("UPSTREAM_AUTH=forward без человека: пересылать нечего")
	case c.User == "none" && c.System == SystemOnBehalf:
		return errors.New("UPSTREAM_AUTH=on_behalf без человека: не от чьего имени")
	}
	return nil
}
