// Package mcpserver собирает MCP-сервер: инструменты Agent API (*_query из реестра сущностей и команды
// с подтверждением) и свои инструменты (Toolset), и отдаёт его по Streamable HTTP.
//
// Свой инструмент, который не ложится в сущности (например, whoami), подключается в своём модуле:
//
//	fx.Provide(mcpserver.AsToolset(NewProfileTools))
package mcpserver

import (
	"context"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/agent"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/mcpadapter"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
)

// Module даёт *Servers и *Handler.
var Module = fx.Module("mcpserver",
	fx.Provide(New, NewHandler),
)

// Название и версия сервера видны платформе при подключении (initialize).
// ПОМЕНЯЙТЕ на название своей системы.
const (
	serverName    = "example-mcp"
	serverTitle   = "Пример системы"
	serverVersion = "0.2.0"
)

// instructions — общая подсказка модели про сервер целиком.
const instructions = `Сервер работает с системой «Пример» от имени вошедшего человека: видно только то, что видно ему.
Инструменты *_query отвечают на вопрос одним вызовом: нужные поля, связи (expand), фильтр по названиям,
подсчёты (aggregate) и выборка по ключам (ids) — не вызывайте инструмент на каждую запись.
Команды изменяют данные только после подтверждения человека. Даты — ГГГГ-ММ-ДД.`

// Toolset — группа своих инструментов, которая сама добавляет себя на сервер.
type Toolset interface {
	Register(s *mcp.Server)
}

// AsToolset кладёт результат конструктора в группу "mcp_tools", откуда New забирает все наборы.
func AsToolset(constructor any) any {
	return fx.Annotate(constructor, fx.As(new(Toolset)), fx.ResultTags(`group:"mcp_tools"`))
}

// Params — зависимости сервера.
type Params struct {
	fx.In

	Logger     *slog.Logger
	Registerer prometheus.Registerer
	Engine     *query.Engine
	Gate       *action.Gate `optional:"true"`
	Commands   agent.Commands
	Toolsets   []Toolset `group:"mcp_tools"`
}

// Servers — полный сервер и закрытый (пустой) для недопущенных (Caller.Denied: роль не та, человека нет
// в системе): у закрытого пустые списки инструментов, ресурсов и промптов, а вызовы получают 403 (Handler).
type Servers struct {
	Full, Closed *mcp.Server
}

// capabilities объявлены явно: у закрытого сервера тоже есть tools/resources/prompts — просто пустые
// списки, а не «метод не поддерживается» (иначе платформа сочла бы сервер сломанным).
var capabilities = &mcp.ServerCapabilities{
	Tools:     &mcp.ToolCapabilities{},
	Resources: &mcp.ResourceCapabilities{},
	Prompts:   &mcp.PromptCapabilities{},
}

// New создаёт оба сервера.
func New(p Params) (*Servers, error) {
	impl := &mcp.Implementation{Name: serverName, Title: serverTitle, Version: serverVersion}
	opts := &mcp.ServerOptions{Instructions: instructions, Logger: p.Logger, Capabilities: capabilities,
		// Списки зависят от роли и человека: кэшировать их можно только для этого человека и не дольше ответа.
		// По умолчанию SDK пишет cacheScope "public" — промежуточный кэш отдал бы чужой роли чужой список.
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.CacheScope, c.TTLMs = "private", 0
		}}
	s := mcp.NewServer(impl, opts)

	ad := &mcpadapter.Adapter{Engine: p.Engine, Gate: p.Gate, Commands: p.Commands.List, Log: p.Logger, Metrics: p.Registerer}
	if err := ad.Register(s); err != nil {
		return nil, err
	}
	for _, ts := range p.Toolsets {
		ts.Register(s)
	}
	obs, err := newObserver(p.Registerer, p.Logger, ad)
	if err != nil {
		return nil, err
	}
	s.AddReceivingMiddleware(obs.middleware)
	return &Servers{Full: s, Closed: mcp.NewServer(impl, opts)}, nil
}
