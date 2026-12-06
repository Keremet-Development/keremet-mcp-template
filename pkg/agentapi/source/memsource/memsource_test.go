package memsource_test

import (
	"testing"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sourcetest"
)

func TestConformanceFull(t *testing.T) {
	sourcetest.Run(t, func(t *testing.T, recs []expr.Record) source.Source {
		return memsource.New(memsource.Full()).Put(sourcetest.Entity, recs...)
	})
}

func TestConformanceMinimal(t *testing.T) {
	// источник, который не умеет почти ничего: только eq и первая страница
	sourcetest.Run(t, func(t *testing.T, recs []expr.Record) source.Source {
		return memsource.New(source.Capabilities{Operators: map[expr.Op]bool{expr.Eq: true}}).Put(sourcetest.Entity, recs...)
	})
}
