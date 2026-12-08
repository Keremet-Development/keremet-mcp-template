// Package mcpadapter — Agent API поверх MCP (go-sdk): инструменты *_query из реестра сущностей и команды
// с подтверждением, ошибки — isError со structuredContent.error, гриф и подтверждение — в _meta.
//
//	ad := &mcpadapter.Adapter{Engine: eng, Gate: gate, Commands: cmds, Log: log, Metrics: reg}
//	if err := ad.Register(server); err != nil { … }
//
// Вызывающий (caller.Caller) берётся из контекста — его кладёт auth.Guard.
package mcpadapter

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// Adapter — регистрация Agent API на MCP-сервере.
type Adapter struct {
	Engine   *query.Engine
	Gate     *action.Gate
	Commands []action.Command
	Log      *slog.Logger
	// Metrics — куда регистрировать метрики; nil — без метрик.
	Metrics prometheus.Registerer
	// CommandVisible — видна ли команда вызывающему в tools/list; nil — всем допущенным.
	CommandVisible func(ctx context.Context, c caller.Caller, name string) bool
	// Texts — переводы на ky и en текстов команд и своих инструментов (title, description, описания
	// аргументов) по русскому тексту. Тексты сущностей — Engine.Texts.
	Texts i18n.Catalog

	localized sync.Map // i18n.Lang → map[имя]*mcp.Tool: инструменты *_query на этом языке

	m       *metrics
	entity  map[string]string // инструмент → сущность
	command map[string]action.Command
}

type metrics struct {
	calls    *prometheus.CounterVec
	duration *prometheus.HistogramVec
	rows     *prometheus.HistogramVec
}

func (a *Adapter) log() *slog.Logger {
	if a.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return a.Log
}

func ptr[T any](v T) *T { return &v }

// Register добавляет инструменты и middleware на сервер.
func (a *Adapter) Register(s *mcp.Server) error {
	if err := a.registerMetrics(); err != nil {
		return err
	}
	a.entity, a.command = map[string]string{}, map[string]action.Command{}
	if a.Engine != nil {
		for _, t := range a.Engine.Tools() {
			a.entity[t.Name] = t.Entity
			if t.Short {
				a.log().Warn("схема инструмента слишком большая — короткий режим без enum путей: упростите или разбейте реестр",
					slog.String("tool", t.Name), slog.Int("size", query.Size(t.Name, t.Description, t.InputSchema)))
			}
			s.AddTool(queryTool(t), a.queryHandler(t.Name, t.Entity))
		}
	}
	if a.Gate != nil && a.Gate.Mode != action.Disabled {
		for _, cmd := range a.Commands {
			spec := cmd.Spec()
			if _, dup := a.entity[spec.Name]; dup {
				return errors.New("mcpadapter: имя команды совпадает с инструментом чтения: " + spec.Name)
			}
			a.command[spec.Name] = cmd
			s.AddTool(&mcp.Tool{
				Name: spec.Name, Title: spec.Title, Description: spec.Description + commandNote,
				InputSchema: a.Gate.InputSchema(cmd),
				Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(spec.Destructive), OpenWorldHint: ptr(false)},
			}, a.commandHandler(cmd))
		}
	}
	s.AddReceivingMiddleware(a.filterLists)
	return nil
}

func queryTool(t query.Tool) *mcp.Tool {
	tool := &mcp.Tool{
		Name: t.Name, Title: t.Title, Description: t.Description, InputSchema: t.InputSchema,
		// у читающего destructive и idempotent не значат ничего, title — уже выше: лишнее уходит модели в каждом запросе
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}
	if t.OutputSchema != nil {
		tool.OutputSchema = t.OutputSchema
	}
	return tool
}

//go:embed i18n/*.json
var textsFS embed.FS

// texts — переводы текстов адаптера (ky, en).
var texts = i18n.MustLoad(textsFS, "i18n")

const commandNote = " Нужно подтверждение человека: первый вызов показывает ему, что изменится; повторять вызов не нужно."

func (a *Adapter) registerMetrics() error {
	if a.Metrics == nil || a.m != nil {
		return nil
	}
	a.m = &metrics{
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "agentapi_tool_calls_total",
			Help: "Вызовы инструментов Agent API по инструменту, исходу и причине ошибки."}, []string{"tool", "status", "reason"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "agentapi_tool_call_duration_seconds",
			Help: "Время вызова инструмента.", Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30}}, []string{"tool"}),
		rows: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "agentapi_query_rows",
			Help: "Строк прочитано из источников на запрос.", Buckets: []float64{1, 10, 50, 100, 500, 1000, 2000}}, []string{"tool"}),
	}
	for _, c := range []prometheus.Collector{a.m.calls, a.m.duration, a.m.rows} {
		if err := a.Metrics.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// Owns — инструмент зарегистрирован адаптером (журнал и метрики у него свои).
func (a *Adapter) Owns(name string) bool {
	_, q := a.entity[name]
	_, c := a.command[name]
	return q || c
}

// From — вызывающий: из контекста (auth.Guard), иначе из TokenInfo запроса (если вход сделан через go-sdk).
func From(ctx context.Context, req *mcp.CallToolRequest) caller.Caller {
	c := caller.From(ctx)
	if c.User != nil || c.Client != nil || req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return c
	}
	if tc, ok := req.Extra.TokenInfo.Extra["caller"].(caller.Caller); ok {
		return tc
	}
	return c
}

// gate — общие проверки до вызова.
func gate(c caller.Caller) *apierr.Error {
	switch {
	case c.DiscoveryOnly:
		return apierr.New(apierr.PermissionDenied, apierr.ReasonDiscoveryOnly,
			"Ключ платформы без человека подходит только для списка инструментов. Вызов нужен от имени человека.").WithRetry(false, 0)
	case c.Denied != "":
		return apierr.New(apierr.PermissionDenied, c.Denied, "Вы не допущены к этой системе.").WithRetry(false, 0)
	}
	return nil
}

func (a *Adapter) queryHandler(tool, entity string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()
		c := From(ctx, req)
		if e := gate(c); e != nil {
			return a.finish(ctx, tool, c, start, nil, e, nil), nil
		}
		res, err := a.Engine.Query(ctx, c, entity, req.Params.Arguments)
		if err != nil {
			return a.finish(ctx, tool, c, start, nil, apierr.As(err), nil), nil
		}
		out := result(res.Body)
		if res.Classification != "" {
			out.Meta = mcp.Meta{"classification": string(res.Classification)}
		}
		return a.finish(ctx, tool, c, start, out, nil, &res.Stats), nil
	}
}

func (a *Adapter) commandHandler(cmd action.Command) mcp.ToolHandler {
	name := cmd.Spec().Name
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		start := time.Now()
		c := From(ctx, req)
		if e := gate(c); e != nil {
			return a.finish(ctx, name, c, start, nil, e, nil), nil
		}
		consent, _ := req.Params.Meta[action.MetaConsent].(string)
		out, err := a.Gate.Call(ctx, c, cmd, req.Params.Arguments, consent)
		if err != nil {
			ae := apierr.As(err)
			res := a.finish(ctx, name, c, start, nil, ae, nil)
			// новая подготовка после CONFIRMATION_EXPIRED / TARGET_CHANGED — платформа снова спросит человека
			if conf, ok := ae.Details.Confirmation.(*action.Confirmation); ok {
				res.Meta = mcp.Meta{action.MetaConfirmation: conf}
			}
			return res, nil
		}
		res := result(out.Body)
		if out.Confirmation != nil {
			res.Meta = mcp.Meta{action.MetaConfirmation: out.Confirmation}
		}
		return a.finish(ctx, name, c, start, res, nil, nil), nil
	}
}

func result(body map[string]any) *mcp.CallToolResult {
	b, _ := json.Marshal(body)
	return &mcp.CallToolResult{StructuredContent: json.RawMessage(b), Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

// ErrorResult — ошибка операции для модели: isError, текст и structuredContent.error.
func ErrorResult(e *apierr.Error) *mcp.CallToolResult {
	body := map[string]any{"error": e.Body()}
	b, _ := json.Marshal(body)
	return &mcp.CallToolResult{IsError: true, StructuredContent: json.RawMessage(b),
		Content: []mcp.Content{&mcp.TextContent{Text: e.Text()}}}
}

// finish — ответ, журнал и метрики. В журнал — форма запроса, но не значения и не ответ.
func (a *Adapter) finish(ctx context.Context, tool string, c caller.Caller, start time.Time, res *mcp.CallToolResult,
	e *apierr.Error, st *query.Stats) *mcp.CallToolResult {
	elapsed := time.Since(start)
	rid := upstream.InboundFrom(ctx).RequestID
	status, reason := "ok", ""
	if e != nil {
		e.RequestID = rid
		status, reason = "error", e.Reason
		res = ErrorResult(e)
	}
	attrs := []slog.Attr{slog.String("tool", tool), slog.String("status", status), slog.Duration("duration", elapsed),
		slog.String("request_id", rid), slog.String("client", c.ClientID()), slog.String("user_id", c.UserID())}
	if c.User != nil && len(c.User.Roles) > 0 {
		attrs = append(attrs, slog.Any("roles", c.User.Roles))
	}
	if e != nil {
		attrs = append(attrs, slog.String("code", string(e.Code)), slog.String("reason", e.Reason))
		if cause := errors.Unwrap(e); cause != nil {
			attrs = append(attrs, slog.String("cause", upstream.Sanitize(cause.Error(), 300)))
		}
	}
	if st != nil {
		attrs = append(attrs, slog.Any("fields", st.Fields), slog.Any("filter_keys", st.FilterKeys), slog.Any("expand", st.Expand),
			slog.Bool("aggregate", st.Aggregate), slog.Int64("source_calls", st.SourceCalls), slog.Int64("rows", st.Rows),
			slog.Bool("truncated", st.Truncated))
	}
	level := slog.LevelInfo
	if e != nil {
		level = slog.LevelWarn
		if e.Code == apierr.Internal || e.Code == apierr.Unknown {
			level = slog.LevelError
		}
	}
	a.log().LogAttrs(ctx, level, "вызов инструмента", attrs...)
	if a.m != nil {
		a.m.calls.WithLabelValues(tool, status, reason).Inc()
		a.m.duration.WithLabelValues(tool).Observe(elapsed.Seconds())
		if st != nil {
			a.m.rows.WithLabelValues(tool).Observe(float64(st.Rows))
		}
	}
	return res
}

// filterLists — tools/list по правам: не допущенному — пусто; инструменты сущностей — только доступные.
// Платформа без человека видит всё (чтобы показать инструменты в консоли).
func (a *Adapter) filterLists(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		list, ok := res.(*mcp.ListToolsResult)
		if err != nil || !ok {
			return res, err
		}
		c := caller.From(ctx)
		if c.DiscoveryOnly {
			list.Tools = a.localize(ctx, list.Tools)
			return list, nil
		}
		if c.Denied != "" {
			return &mcp.ListToolsResult{Tools: []*mcp.Tool{}}, nil
		}
		kept := make([]*mcp.Tool, 0, len(list.Tools))
		for _, t := range list.Tools {
			if ent, ok := a.entity[t.Name]; ok && !a.Engine.CanQuery(ctx, c, ent) {
				continue
			}
			if cmd, ok := a.command[t.Name]; ok {
				if c.User == nil || (c.IsSuper() && !cmd.Spec().Super) || (a.CommandVisible != nil && !a.CommandVisible(ctx, c, t.Name)) {
					continue
				}
			}
			kept = append(kept, t)
		}
		list.Tools = a.localize(ctx, kept)
		return list, nil
	}
}

// localize — инструменты на языке запроса (Accept-Language → i18n.With в auth.Guard). Зарегистрированные
// инструменты не меняются: на каждый язык — копии.
func (a *Adapter) localize(ctx context.Context, tools []*mcp.Tool) []*mcp.Tool {
	l := i18n.From(ctx)
	if l == i18n.RU {
		return tools
	}
	cat := texts.Merge(a.Texts)
	queries := a.queryTools(l)
	out := make([]*mcp.Tool, len(tools))
	for i, t := range tools {
		if q, ok := queries[t.Name]; ok {
			out[i] = q
			continue
		}
		c := *t
		c.Title = cat.T(l, t.Title)
		if cmd, ok := a.command[t.Name]; ok {
			c.Description = cat.T(l, cmd.Spec().Description) + cat.T(l, commandNote)
		} else {
			c.Description = cat.T(l, t.Description)
		}
		c.InputSchema = cat.Localize(l, asJSON(t.InputSchema))
		if t.OutputSchema != nil {
			c.OutputSchema = cat.Localize(l, asJSON(t.OutputSchema))
		}
		out[i] = &c
	}
	return out
}

// queryTools — инструменты *_query на языке l (строятся один раз на язык).
func (a *Adapter) queryTools(l i18n.Lang) map[string]*mcp.Tool {
	if v, ok := a.localized.Load(l); ok {
		return v.(map[string]*mcp.Tool)
	}
	m := map[string]*mcp.Tool{}
	if a.Engine != nil {
		for _, t := range a.Engine.ToolsIn(l) {
			m[t.Name] = queryTool(t)
		}
	}
	a.localized.Store(l, m)
	return m
}

// asJSON — схема как обычное JSON-значение (go-sdk хранит и *jsonschema.Schema).
func asJSON(v any) any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(b, &out) != nil {
		return v
	}
	return out
}
