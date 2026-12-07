package query_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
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
	for _, want := range []string{"aggregate", "Asia/Bishkek", "доступные вам"} {
		if !strings.Contains(sel.Description, want) {
			t.Errorf("в описании нет %q: %s", want, sel.Description)
		}
	}
	// плоская схема: без рекурсивных $defs, пути глубины 1, операторы и справочники — в описании filter
	raw, _ := json.Marshal(sel.InputSchema)
	for _, banned := range []string{"$defs", "filter_", "expand_", `"state.name.`} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("во входной схеме %q: %s", banned, raw)
		}
	}
	filter := sel.InputSchema["properties"].(map[string]any)["filter"].(map[string]any)
	for _, want := range []string{"between", "search: title, state.name", "status: приём документов|"} {
		if !strings.Contains(filter["description"].(string), want) {
			t.Errorf("в описании filter нет %q: %s", want, filter["description"])
		}
	}
	if sel.Short || query.Size(sel.Name, sel.Description, sel.InputSchema) > 5000 {
		t.Errorf("схема примера больше цели: %d", query.Size(sel.Name, sel.Description, sel.InputSchema))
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
		`{"expand": {"stat": {}}}`,
		`{"aggregate": {"metricz": {}}}`,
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
}

// То, чего больше нет в схеме, проверяет сервер: ошибка с подсказкой, по которой модель исправит вызов.
func TestUnlistedArgumentsExplained(t *testing.T) {
	e := envs(t)[0]
	// путь глубины 2 в схеме не перечислен, но принимается
	run(t, e, admin, "candidate", `{"filter": {"selection.state.name": "Минфин"}, "limit": 0}`)

	cases := []struct {
		args, reason, want string
	}{
		{`{"filter": {"candidates": {"any": {"fioo": "Асанов"}}}}`, apierr.ReasonUnknownField, "fio"},
		{`{"filter": {"candidates": {"some": {"fio": "Асанов"}}}}`, apierr.ReasonInvalidOperator, "any"},
		{`{"filter": {"title": {"gt": 5}}}`, apierr.ReasonInvalidOperator, ""},
		{`{"filter": {"status": "черновик"}}`, "", ""},
		{`{"sort": ["budget"]}`, "", ""},
		{`{"expand": {"state": {"limit": 3}}}`, "", ""},
	}
	for _, c := range cases {
		ae := runErr(t, e, admin, "selection", c.args)
		text, _ := json.Marshal(ae.Body())
		if c.reason != "" && ae.Reason != c.reason {
			t.Errorf("%s: причина %s, ждали %s: %s", c.args, ae.Reason, c.reason, text)
		}
		if ae.Message == "" || c.want != "" && !strings.Contains(string(text), c.want) {
			t.Errorf("%s: нет подсказки %q: %s", c.args, c.want, text)
		}
	}
}
