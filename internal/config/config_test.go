package config

import (
	"testing"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/setup"
)

func TestLoad(t *testing.T) {
	t.Setenv("SYSTEM_URL", "http://sys")
	t.Setenv("AUTH_MODE", "user_token")
	t.Setenv("SHUTDOWN_TIMEOUT", "5s")
	cfg, err := Load(setup.Proxy)
	if err != nil || cfg.Path != "/mcp" || cfg.ShutdownTimeout.Seconds() != 5 || cfg.Agent.UserAuth != "passthrough" {
		t.Fatalf("%v %+v", err, cfg)
	}
	if _, err := Load(setup.Standalone); err == nil {
		t.Fatal("самостоятельному нужен DATABASE_URL")
	}
	t.Setenv("SHUTDOWN_TIMEOUT", "пять")
	if _, err := Load(setup.Proxy); err == nil {
		t.Fatal("плохая длительность")
	}
}
