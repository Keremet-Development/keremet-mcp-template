// Package mcpserver собирает MCP-сервер: инструменты Agent API (*_query из реестра сущностей и команды
// с подтверждением) и свои инструменты (Toolset), и отдаёт его по Streamable HTTP.
//
// Свой инструмент, который не ложится в сущности (например, whoami), подключается в своём модуле:
//
//	fx.Provide(mcpserver.AsToolset(NewProfileTools))
package mcpserver

import (
	"context"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/texts"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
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

// instructions — 1–3 фразы, главное в первых 120 символах: что умеет сервер (по ней агент выбирает сервер из каталога).
// Как пользоваться инструментами — в их описаниях. ПОМЕНЯЙТЕ на свою систему.
const instructions = `Пример системы: документы и архив, от имени вошедшего человека; изменения — с подтверждением.`

// localizeInstructions — instructions на языке человека (Accept-Language).
func localizeInstructions(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil {
			return res, err
		}
		l := i18n.From(ctx)
		switch r := res.(type) {
		case *mcp.InitializeResult: // протокол до 2026
			c := *r
			c.Instructions = texts.Catalog.T(l, r.Instructions)
			return &c, nil
		case *mcp.DiscoverResult: // server/discover
			c := *r
			c.Instructions = texts.Catalog.T(l, r.Instructions)
			return &c, nil
		}
		return res, nil
	}
}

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

	ad := &mcpadapter.Adapter{Engine: p.Engine, Gate: p.Gate, Commands: p.Commands.List, Log: p.Logger, Metrics: p.Registerer,
		Texts: texts.Catalog}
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
	s.AddReceivingMiddleware(obs.middleware, localizeInstructions)
	closed := mcp.NewServer(impl, opts)
	closed.AddReceivingMiddleware(localizeInstructions)
	return &Servers{Full: s, Closed: closed}, nil
}
