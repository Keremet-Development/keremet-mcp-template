// Package app собирает приложение из модулей. Новый модуль подключается здесь одной строкой.
package app

import (
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/httpserver"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/logger"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/mcpserver"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/metrics"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/tools"
)

// Module — приложение целиком.
var Module = fx.Options(
	// Основа.
	config.Module,
	logger.Module,
	logger.WithFxLogger,
	metrics.Module,

	// Система и вход.
	system.Module,
	auth.Module,

	// MCP и инструменты.
	mcpserver.Module,
	tools.Module,

	// HTTP: MCP-эндпоинт и пробы.
	httpserver.Module,
)
