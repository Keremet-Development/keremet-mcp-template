// Package tools — свои инструменты, которые не ложатся в сущности Agent API. Пример: whoami.
//
// Данные системы отдавайте через сущности (*_query) и команды — не через отдельные get_x/list_x:
// иначе модель снова будет вызывать инструмент на каждую запись (см. docs/agent-api).
//
// Новый инструмент: метод с сигнатурой
//
//	func(ctx, *mcp.CallToolRequest, ВходнаяСтруктура) (*mcp.CallToolResult, ВыходнаяСтруктура, error)
//
// и строка mcp.AddTool в Register. Вызывающий — caller.From(ctx).
package tools

import (
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/mcpserver"
)

// Module добавляет инструменты на MCP-сервер.
var Module = fx.Module("tools",
	fx.Provide(mcpserver.AsToolset(New)),
)

// Tools — свои инструменты.
type Tools struct {
	log *slog.Logger
}

// New создаёт набор инструментов.
func New(log *slog.Logger) *Tools { return &Tools{log: log} }

// Register добавляет инструменты на сервер (реализует mcpserver.Toolset).
func (t *Tools) Register(s *mcp.Server) {
	t.registerProfile(s)
}
