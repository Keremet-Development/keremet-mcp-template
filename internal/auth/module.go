// Package auth — вход в сервер: собирает auth.Guard библиотеки из настроек (оси клиента и человека).
package auth

import (
	"log/slog"

	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
)

// Module даёт *auth.Guard. Прокси проверяет сквозной токен через GET /me системы.
var Module = fx.Module("auth", fx.Provide(NewGuard))

// Params — зависимости входа. System нет у самостоятельного сервера; Linked — поиск человека по ПИН
// (USER_MODE=linked), если приложение его даёт.
type Params struct {
	fx.In
	Config *config.Config
	Log    *slog.Logger
	System *system.Client  `optional:"true"`
	Linked auth.UserFinder `optional:"true"`
}

// NewGuard собирает проверку входа.
func NewGuard(p Params) (*auth.Guard, error) {
	var me auth.MeFunc
	if p.System != nil {
		me = p.System.Me
	}
	g, err := p.Config.Agent.Guard(me, p.Linked)
	if err != nil {
		return nil, err
	}
	g.Log = p.Log
	return g, nil
}
