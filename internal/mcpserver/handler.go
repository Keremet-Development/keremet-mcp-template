package mcpserver

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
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
func NewHandler(cfg *config.Config, s *mcp.Server, guard *auth.Guard) *Handler {
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	return &Handler{Path: cfg.Path, Handler: guard.Wrap(h)}
}
