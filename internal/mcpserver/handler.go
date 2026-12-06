package mcpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// Handler — HTTP-обработчик MCP-эндпоинта (по умолчанию /mcp) вместе с проверкой входа.
type Handler struct {
	Path string
	http.Handler
}

// NewHandler отдаёт сервер по Streamable HTTP.
//
// Stateless: сервер не хранит сессий в памяти, поэтому любой экземпляр за балансировщиком
// ответит на любой запрос, а перезапуск не рвёт работу агентов. Вызывающего (caller.Caller) кладёт
// в контекст запроса auth.Guard — в stateless-режиме go-sdk передаёт этот контекст обработчикам.
// JSONResponse: ответ — обычный JSON, а не поток SSE; платформа понимает оба.
//
// Недопущенный (Caller.Denied) — не 401 (платформа поняла бы «войдите заново»): пустой сервер и 403 на вызовы.
func NewHandler(cfg *config.Config, servers *Servers, guard *auth.Guard) *Handler {
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if caller.From(r.Context()).Denied != "" {
			return servers.Closed
		}
		return servers.Full
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return &Handler{Path: cfg.Path, Handler: guard.Wrap(denyCalls(h))}
}

// calls — методы, которые что-то выполняют или читают данные (а не списки).
var calls = map[string]bool{
	"tools/call":          true,
	"resources/read":      true,
	"resources/subscribe": true,
	"prompts/get":         true,
	"completion/complete": true,
}

// maxRPC — предел тела запроса, который читаем, чтобы узнать метод.
const maxRPC = 8 << 20

// denyCalls — недопущенному на вызов HTTP 403 с причиной (ROLE_NOT_ALLOWED, USER_NOT_FOUND).
func denyCalls(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := caller.From(r.Context())
		if c.Denied == "" || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRPC))
		if err != nil {
			http.Error(w, "не удалось прочитать запрос", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(body, &msg) == nil && calls[msg.Method] {
			auth.WriteRPCError(w, http.StatusForbidden, apierr.New(apierr.PermissionDenied, c.Denied,
				"Нет доступа к этой системе.").WithRetry(false, 0))
			return
		}
		next.ServeHTTP(w, r)
	})
}
