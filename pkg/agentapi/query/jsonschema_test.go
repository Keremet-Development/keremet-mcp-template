package query_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
)

func compile(t *testing.T, m map[string]any) *jsonschema.Resolved {
	t.Helper()
	b, _ := json.Marshal(m)
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(nil)
	if err != nil {
		t.Fatalf("схема не собирается: %v", err)
	}
	return r
}

func TestToolSchemas(t *testing.T) {
	store := memsource.New(memsource.Full())
	fill(store)
	eng, err := query.NewEngine(registry(store), []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	tools := eng.Tools()
	if len(tools) != 2 || tools[0].Name != "selections_query" || tools[1].Name != "candidates_query" {
		t.Fatalf("инструменты только у корневых сущностей: %+v", tools)
	}
	sel := tools[0]
	for _, want := range []string{"aggregate", "expand (state, candidates)", "Справочники (status)", "Asia/Bishkek", "доступные вам"} {
		if !strings.Contains(sel.Description, want) {
			t.Errorf("в описании нет %q: %s", want, sel.Description)
		}
	}
	in := compile(t, sel.InputSchema)
	good := []string{
		`{}`,
		`{"ids": [101, 102], "fields": ["title", "state.name", "days_left"]}`,
		`{"filter": {"status": "приём документов", "deadline": {"between": ["today", "+7d"]}}}`,
		`{"filter": {"or": [{"title": {"contains": "юрист"}}, {"not": {"budget": {"gte": 90000}}}]}}`,
		`{"filter": {"candidates": {"count": {"gt": 10}}, "state.name": {"contains": "эконом"}}}`,
		`{"expand": {"candidates": {"fields": ["fio"], "filter": {"result": "допущен"}, "sort": ["-score"], "limit": 3, "expand": {"selection": {"fields": ["title"]}}}}}`,
		`{"aggregate": {"group_by": ["state.name", {"field": "deadline", "by": "month"}], "metrics": {"count": true, "sum": ["budget"]}}}`,
	}
	for _, args := range good {
		var v any
		_ = json.Unmarshal([]byte(args), &v)
		if err := in.Validate(v); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
	bad := []string{
		`{"fields": ["titel"]}`,
		`{"limitt": 5}`,
		`{"filter": {"status": "черновик"}}`,
		`{"filter": {"title": {"gt": 5}}}`,
		`{"sort": ["budget"]}`,
		`{"expand": {"state": {"limit": 3}}}`,
	}
	for _, args := range bad {
		var v any
		_ = json.Unmarshal([]byte(args), &v)
		if err := in.Validate(v); err == nil {
			t.Errorf("%s: схема пропустила", args)
		}
	}

	out := compile(t, sel.OutputSchema)
	for _, args := range []string{`{"fields": ["title", "state.name"], "expand": {"candidates": {"limit": 2}}}`, `{"aggregate": {"group_by": ["status"]}}`} {
		res, err := eng.Query(context.Background(), admin, "selection", []byte(args))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res.Body)
		var v any
		_ = json.Unmarshal(b, &v)
		if err := out.Validate(v); err != nil {
			t.Errorf("ответ %s не по outputSchema: %v", args, err)
		}
	}
	// маскированный телефон — строка в ответе
	cand := compile(t, tools[1].OutputSchema)
	res, err := eng.Query(context.Background(), finUser, "candidate", []byte(`{"fields": ["fio", "phone"], "limit": 2}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Body)
	var v any
	_ = json.Unmarshal(b, &v)
	if err := cand.Validate(v); err != nil {
		t.Errorf("кандидаты: %v", err)
	}
}
