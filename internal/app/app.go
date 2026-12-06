// Package app собирает приложение из модулей. Новый модуль подключается здесь одной строкой.
//
// Два вида сервера:
//
//	Proxy      — над API другой системы (cmd/server): сущности через restsource, права — у системы.
//	Standalone — со своей базой (cmd/standalone): сущности через sqlsource, права — в описаниях сущностей.
package app

import (
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/agent"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/example"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/httpserver"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/logger"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/mcpserver"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/metrics"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/standalone"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/tools"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/setup"
)

// Base — общее для обоих видов: настройки, журнал, метрики, вход, Agent API, MCP и HTTP.
var Base = fx.Options(
	config.Module,
	logger.Module,
	logger.WithFxLogger,
	metrics.Module,

	auth.Module,
	agent.Module,

	mcpserver.Module,
	tools.Module,

	httpserver.Module,
)

// Proxy — сервер над API другой системы.
var Proxy = fx.Options(
	fx.Supply(setup.Proxy),
	Base,
	system.Module,
	example.Module, // ПОМЕНЯЙТЕ: сущности и команды своей системы
)

// Standalone — сервер со своей базой.
var Standalone = fx.Options(
	fx.Supply(setup.Standalone),
	Base,
	standalone.Module, // ПОМЕНЯЙТЕ: свои таблицы, сущности и права
)
