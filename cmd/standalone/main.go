// Команда standalone — MCP-сервер со своей базой (DATABASE_URL) и своими правами.
// Настройки — переменные окружения (см. README).
package main

import (
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/app"
)

func main() {
	fx.New(app.Standalone).Run()
}
