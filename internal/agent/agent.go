// Package agent — Agent API в приложении: движок запросов над реестром сущностей, хранилище и шлюз
// подтверждений, проверка настроек входа при запуске.
//
// Реестр (*schema.Registry) и команды (группа "agent_commands") дают модули сущностей: internal/example
// у прокси, internal/standalone у самостоятельного сервера. Команда добавляется одной строкой:
//
//	fx.Provide(agent.AsCommand(NewItemArchive))
package agent

import (
	"context"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/texts"

	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

// Module даёт *query.Engine и *action.Gate.
var Module = fx.Module("agent",
	fx.Provide(NewEngine, NewGate),
	fx.Invoke(check),
)

// AsCommand кладёт команду в группу "agent_commands".
func AsCommand(constructor any) any {
	return fx.Annotate(constructor, fx.As(new(action.Command)), fx.ResultTags(`group:"agent_commands"`))
}

// Commands — все команды приложения.
type Commands struct {
	fx.In
	List []action.Command `group:"agent_commands"`
}

// NewEngine — движок над реестром.
func NewEngine(cfg *config.Config, reg *schema.Registry) (*query.Engine, error) {
	if cfg.Agent.ResponseBudget > 0 {
		reg.Limits.ResponseBudget = cfg.Agent.ResponseBudget
	}
	eng, err := query.NewEngine(reg, cfg.Agent.CursorSecret)
	if err != nil {
		return nil, err
	}
	eng.Texts = texts.Catalog
	return eng, nil
}

// GateParams — зависимости шлюза. System нет у самостоятельного сервера.
type GateParams struct {
	fx.In
	LC     fx.Lifecycle
	Config *config.Config
	Cmds   Commands
	System *system.Client `optional:"true"`
}

// NewGate — шлюз подтверждений. Нет команд — nil (запись не регистрируется).
func NewGate(p GateParams) (*action.Gate, error) {
	if len(p.Cmds.List) == 0 || p.Config.Agent.Confirmation == action.Disabled {
		return nil, nil
	}
	store, closeStore, err := p.Config.Agent.Store(context.Background())
	if err != nil {
		return nil, err
	}
	p.LC.Append(fx.StopHook(closeStore))
	var sys = p.System
	if sys == nil {
		return p.Config.Agent.Gate(store, nil)
	}
	return p.Config.Agent.Gate(store, sys.Client)
}

// check — опасная настройка входа не стартует.
func check(cfg *config.Config, reg *schema.Registry, cmds Commands) error {
	allPublic := true
	for _, e := range reg.Entities() {
		if !e.Public {
			allPublic = false
		}
	}
	return cfg.Agent.Check(allPublic, len(cmds.List) > 0)
}
