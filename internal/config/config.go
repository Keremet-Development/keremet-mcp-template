// Package config читает настройки сервера из переменных окружения.
//
// Общие настройки сервера — здесь, настройки Agent API (вход, система, подтверждение) — в pkg/agentapi/setup.
// Все переменные перечислены в README и в .env.example.
package config

import (
	"fmt"
	"os"
	"time"

	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/setup"
)

// Module даёт *Config. Вид сервера (setup.Proxy или setup.Standalone) подаёт приложение: fx.Supply.
var Module = fx.Module("config", fx.Provide(Load))

// Config — все настройки сервера.
type Config struct {
	// Addr — где слушать MCP и /healthz, /readyz. Например ":8080".
	Addr string
	// MetricsAddr — где отдавать /metrics, например ":9090". Пусто — метрики не отдаются.
	MetricsAddr string
	// Path — путь MCP-эндпоинта. Этот адрес вписывают в консоли платформы.
	Path string
	// LogLevel — debug, info, warn или error.
	LogLevel string
	// ShutdownTimeout — сколько ждать завершения текущих запросов при остановке.
	ShutdownTimeout time.Duration
	// DatabaseURL — база самостоятельного сервера (postgres://…).
	DatabaseURL string

	// Agent — вход, система, подтверждение записи.
	Agent *setup.Settings
}

// Load читает окружение и проверяет, что настройки согласованы.
func Load(kind setup.Kind) (*Config, error) {
	cfg := &Config{
		Addr:            env("ADDR", ":8080"),
		MetricsAddr:     env("METRICS_ADDR", ":9090"),
		Path:            env("MCP_PATH", "/mcp"),
		LogLevel:        env("LOG_LEVEL", "info"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		ShutdownTimeout: 20 * time.Second,
	}
	if v := os.Getenv("SHUTDOWN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("SHUTDOWN_TIMEOUT=%q: ожидается длительность вида 20s: %w", v, err)
		}
		cfg.ShutdownTimeout = d
	}
	if kind == setup.Standalone && cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL не задан: адрес базы самостоятельного сервера")
	}
	agent, err := setup.Load(os.Getenv, kind)
	if err != nil {
		return nil, err
	}
	cfg.Agent = agent
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
