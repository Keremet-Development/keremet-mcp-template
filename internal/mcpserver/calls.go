package mcpserver

import (
	"context"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/mcpadapter"
)

// observer — общие метрики всех вызовов (mcp_tool_calls_total), журнал своих инструментов и запрет вызывать
// свои инструменты без человека. У инструментов Agent API журнал и проверки — в адаптере.
type observer struct {
	calls    *prometheus.CounterVec
	duration *prometheus.HistogramVec
	log      *slog.Logger
	ad       *mcpadapter.Adapter
}

const (
	statusOK       = "ok"
	statusToolErr  = "tool_error"     // инструмент отработал и вернул ошибку (isError)
	statusRejected = "protocol_error" // SDK отклонил вызов: нет такого инструмента, неверные аргументы
)

func newObserver(reg prometheus.Registerer, log *slog.Logger, ad *mcpadapter.Adapter) (*observer, error) {
	o := &observer{
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_tool_calls_total", Help: "Вызовы инструментов MCP по инструменту и исходу.",
		}, []string{"tool", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "mcp_tool_call_duration_seconds", Help: "Время вызова инструмента MCP.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}, []string{"tool", "status"}),
		log: log, ad: ad,
	}
	for _, c := range []prometheus.Collector{o.calls, o.duration} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return o, nil
}

func (o *observer) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if !ok {
			return next(ctx, method, req)
		}
		own := !o.ad.Owns(call.Params.Name)
		c := caller.From(ctx)
		if own && !c.CanCall() {
			reason := c.Denied
			if c.DiscoveryOnly {
				reason = apierr.ReasonDiscoveryOnly
			}
			return mcpadapter.ErrorResult(apierr.New(apierr.PermissionDenied, reason,
				"Вызов нужен от имени допущенного человека.").WithRetry(false, 0)), nil
		}

		start := time.Now()
		res, err := next(ctx, method, req)
		elapsed := time.Since(start)

		// Имя пришло от клиента: в метку — только если SDK принял вызов, иначе меток станет без счёта.
		tool, status := "-", statusRejected
		if r, ok := res.(*mcp.CallToolResult); ok && err == nil {
			tool, status = call.Params.Name, statusOK
			if r.IsError {
				status = statusToolErr
			}
		}
		o.calls.WithLabelValues(tool, status).Inc()
		o.duration.WithLabelValues(tool, status).Observe(elapsed.Seconds())

		if own {
			// В журнал — кто и что вызвал, но не аргументы и не ответ: там могут быть личные данные.
			level := slog.LevelInfo
			if status != statusOK {
				level = slog.LevelWarn
			}
			o.log.LogAttrs(ctx, level, "вызов инструмента", slog.String("tool", call.Params.Name), slog.String("status", status),
				slog.Duration("duration", elapsed), slog.String("user_id", c.UserID()), slog.String("client", c.ClientID()))
		}
		return res, err
	}
}
