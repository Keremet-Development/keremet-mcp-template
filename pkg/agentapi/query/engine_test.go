package query_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/policy"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
)

// Домен для тестов: госорганы, конкурсы, кандидаты. Человек видит конкурсы своих госорганов
// (Attrs["state_ids"]), админ — все. ПИН кандидата виден только админу, телефон — маскирован.

var now = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func day(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }

var statuses = schema.Values(
	"accepting", "приём документов",
	"testing", "тестирование",
	"closed", "завершён",
	"closed_early", "завершён досрочно",
)

func registry(store *memsource.Store) *schema.Registry {
	reg := schema.NewRegistry()
	reg.Limits.ResponseBudget = 100000
	reg.Add(
		&schema.Entity{
			Name: "state", Key: "id", Source: store,
			Fields: []schema.Field{
				{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
				{Name: "name", Type: schema.String, Filterable: true, Sortable: true, Searchable: true, Groupable: true},
			},
		},
		&schema.Entity{
			Name: "selection", Tool: "selections_query", Title: "Ищет конкурсы",
			Description: "Конкурсы на включение в кадровый резерв.",
			Key:         "id", Source: store,
			Fields: []schema.Field{
				{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
				{Name: "title", Type: schema.String, Filterable: true, Sortable: true, Searchable: true},
				{Name: "status", Type: schema.Enum, Dictionary: statuses, Filterable: true, Groupable: true},
				{Name: "state_id", Type: schema.Integer, Filterable: true, Groupable: true},
				{Name: "deadline", Type: schema.Date, Filterable: true, Sortable: true, Groupable: true},
				{Name: "budget", Type: schema.Number, Filterable: true},
				{Name: "days_left", Type: schema.Integer, Filterable: true, Sortable: true, Computed: &schema.Computed{
					DependsOn: []string{"deadline"},
					Fn: func(r expr.Record) any {
						d, ok := r["deadline"].(time.Time)
						if !ok {
							return nil
						}
						return int64(d.Sub(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)).Hours() / 24)
					},
				}},
				{Name: "name", Type: schema.String, Deprecated: "title"},
			},
			Relations: []schema.Relation{
				{Name: "state", Target: "state", Cardinality: schema.One, LocalKey: "state_id", TargetKey: "id"},
				{Name: "candidates", Target: "candidate", Cardinality: schema.Many, LocalKey: "id", TargetKey: "selection_id"},
			},
			DefaultFields: []string{"id", "title", "status", "deadline"},
			DefaultSort:   []string{"deadline"},
			Rows:          policy.UnlessRole(policy.InAttr("state_id", "state_ids"), "admin"),
		},
		&schema.Entity{
			Name: "candidate", Tool: "candidates_query", Title: "Смотрит кандидатов", Description: "Кандидаты конкурсов.",
			Key: "id", Source: store,
			Fields: []schema.Field{
				{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
				{Name: "selection_id", Type: schema.Integer, Filterable: true, Groupable: true},
				{Name: "fio", Type: schema.String, Filterable: true, Sortable: true, Searchable: true},
				{Name: "result", Type: schema.String, Filterable: true, Groupable: true},
				{Name: "score", Type: schema.Number, Filterable: true, Sortable: true},
				{Name: "pin", Type: schema.String, Filterable: true, Visibility: policy.HiddenUnless("admin"), Classification: schema.DSP},
				{Name: "phone", Type: schema.String, Filterable: true, Visibility: policy.MaskedUnless("admin"), Mask: policy.MaskMiddle(3)},
			},
			Relations: []schema.Relation{
				{Name: "selection", Target: "selection", Cardinality: schema.One, LocalKey: "selection_id", TargetKey: "id"},
			},
			DefaultSort: []string{"fio"},
			// кандидаты видны, если виден их конкурс — права через связь
			Rows: policy.UnlessRole(policy.RowFunc(func(_ context.Context, c caller.Caller, _ string) (expr.Node, error) {
				ids, _ := c.User.Attrs["state_ids"].([]any)
				if len(ids) == 0 {
					return policy.Nobody, nil
				}
				return expr.Rel{Relation: "selection", Target: "selection", LocalKey: "selection_id", TargetKey: "id",
					Quant: expr.Any, Filter: expr.Cmp{Field: "state_id", Op: expr.In, Value: ids}, TargetSource: store}, nil
			}), "admin"),
		},
	)
	return reg
}

func fill(store *memsource.Store) {
	store.Put("state",
		expr.Record{"id": int64(1), "name": "Министерство финансов"},
		expr.Record{"id": int64(2), "name": "Министерство экономики"},
		expr.Record{"id": int64(3), "name": "Министерство юстиции"},
	)
	sel := func(id, state int64, title, status string, deadline time.Time, budget any) expr.Record {
		return expr.Record{"id": id, "state_id": state, "title": title, "status": status, "deadline": deadline, "budget": budget}
	}
	store.Put("selection",
		sel(101, 1, "Главный специалист", "accepting", day(10), 50000.0),
		sel(102, 1, "Ведущий специалист", "accepting", day(20), 40000.0),
		sel(103, 1, "Начальник отдела", "closed", day(1), 90000.0),
		sel(201, 2, "Главный экономист", "accepting", day(9), nil),
		sel(202, 2, "Аналитик", "testing", day(15), 30000.0),
		sel(301, 3, "Юрист", "closed_early", day(3), 45000.0),
	)
	cand := func(id, sel int64, fio, result string, score float64) expr.Record {
		return expr.Record{"id": id, "selection_id": sel, "fio": fio, "result": result, "score": score,
			"pin": fmt.Sprintf("2010199%07d", id), "phone": fmt.Sprintf("+99655500%04d", id)}
	}
	var recs []expr.Record
	for i := int64(1); i <= 12; i++ { // у 101 — 12 кандидатов
		result := "допущен"
		if i%4 == 0 {
			result = "не прошёл"
		}
		recs = append(recs, cand(1000+i, 101, fmt.Sprintf("Кандидат %02d", i), result, float64(i)))
	}
	recs = append(recs,
		cand(2001, 102, "Асанов Бакыт", "допущен", 4),
		cand(2002, 102, "Исаева Айгуль", "допущен", 5),
		cand(3001, 201, "Жумабаев Эрлан", "не прошёл", 2),
		cand(4001, 301, "Токтогулов Азамат", "допущен", 3),
	)
	store.Put("candidate", recs...)
}

type env struct {
	name  string
	store *memsource.Store
	eng   *query.Engine
}

// envs — одни и те же данные на источнике, который умеет всё, и на почти ничего не умеющем.
func envs(t *testing.T) []env {
	t.Helper()
	full := memsource.New(memsource.Full())
	// как простой REST: только eq/in, страницы по 3 через offset, без сортировки и total
	minimal := memsource.New(source.Capabilities{Operators: map[expr.Op]bool{expr.Eq: true, expr.In: true}, Offset: true, MaxLimit: 3})
	var out []env
	for _, e := range []struct {
		name  string
		store *memsource.Store
	}{{"full", full}, {"minimal", minimal}} {
		fill(e.store)
		eng, err := query.NewEngine(registry(e.store), []byte("test-secret"))
		if err != nil {
			t.Fatal(err)
		}
		eng.Now = func() time.Time { return now }
		eng.Location = time.UTC
		out = append(out, env{e.name, e.store, eng})
	}
	return out
}

var (
	finUser = caller.Caller{User: &caller.User{ID: "u1", Subject: "21001", Roles: []string{"hr"},
		Attrs: map[string]any{"state_ids": []any{int64(1)}}}}
	admin = caller.Caller{User: &caller.User{ID: "u0", Subject: "1", Roles: []string{"admin"}}}
)

func run(t *testing.T, e env, c caller.Caller, entity, args string) map[string]any {
	t.Helper()
	res, err := e.eng.Query(context.Background(), c, entity, []byte(args))
	if err != nil {
		t.Fatalf("%s: %v", e.name, err)
	}
	// туда и обратно через JSON — как увидит модель
	b, _ := json.Marshal(res.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func runErr(t *testing.T, e env, c caller.Caller, entity, args string) *apierr.Error {
	t.Helper()
	_, err := e.eng.Query(context.Background(), c, entity, []byte(args))
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("%s: ждали ошибку apierr, а %v", e.name, err)
	}
	return ae
}

func items(m map[string]any) []map[string]any {
	raw, _ := m["items"].([]any)
	out := make([]map[string]any, len(raw))
	for i, r := range raw {
		out[i], _ = r.(map[string]any)
	}
	return out
}

func ids(m map[string]any) []int {
	var out []int
	for _, it := range items(m) {
		out = append(out, int(it["id"].(float64)))
	}
	return out
}

func TestListDefaultsAndScope(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			got := run(t, e, finUser, "selection", `{}`)
			// свои госорганы (только 1), сортировка по deadline
			if want := []int{103, 101, 102}; !slices.Equal(ids(got), want) {
				t.Fatalf("ids = %v, ждали %v", ids(got), want)
			}
			if got["total"].(float64) != 3 {
				t.Fatalf("total = %v", got["total"])
			}
			first := items(got)[0]
			if first["status"] != "завершён" || first["deadline"] != "2026-12-01" {
				t.Fatalf("справочник — названием, дата — ГГГГ-ММ-ДД: %v", first)
			}
			if _, ok := first["state_id"]; ok {
				t.Fatalf("лишнее поле в ответе: %v", first)
			}
			all := run(t, e, admin, "selection", `{"limit": 100}`)
			if len(ids(all)) != 6 {
				t.Fatalf("админ видит все: %v", ids(all))
			}
		})
	}
}

func TestPagingCursor(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			var seen []int
			args := `{"limit": 2, "sort": ["-deadline"]}`
			for page := 0; page < 5; page++ {
				got := run(t, e, admin, "selection", args)
				seen = append(seen, ids(got)...)
				next, _ := got["next_cursor"].(string)
				if next == "" {
					if got["truncated"] != false {
						t.Fatalf("без курсора, а truncated: %v", got)
					}
					break
				}
				args = fmt.Sprintf(`{"limit": 2, "sort": ["-deadline"], "cursor": %q}`, next)
			}
			if want := []int{102, 202, 101, 201, 301, 103}; !slices.Equal(seen, want) {
				t.Fatalf("страницы = %v, ждали %v", seen, want)
			}

			first := run(t, e, admin, "selection", `{"limit": 2}`)
			ae := runErr(t, e, admin, "selection", fmt.Sprintf(`{"limit": 2, "sort": ["title"], "cursor": %q}`, first["next_cursor"]))
			if ae.Reason != apierr.ReasonCursorMismatch {
				t.Fatalf("курсор с другой сортировкой: %v", ae)
			}
			ae = runErr(t, e, admin, "selection", `{"cursor": "abc.def"}`)
			if ae.Reason != apierr.ReasonCursorInvalid {
				t.Fatalf("испорченный курсор: %v", ae)
			}
		})
	}
}

func TestFieldsPathsAndDeprecated(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			got := run(t, e, finUser, "selection", `{"fields": ["title", "state.name", "days_left", "name"], "ids": [101]}`)
			it := items(got)[0]
			if it["state"].(map[string]any)["name"] != "Министерство финансов" {
				t.Fatalf("путь state.name: %v", it)
			}
			if it["days_left"].(float64) != 3 {
				t.Fatalf("вычисляемое поле: %v", it)
			}
			notes := fmt.Sprint(got["notes"])
			if !strings.Contains(notes, "устарело") {
				t.Fatalf("устаревшее поле — заметка: %v", notes)
			}
			if it["id"].(float64) != 101 {
				t.Fatalf("id всегда есть: %v", it)
			}
		})
	}
}

func TestFilterDictionaryAndOperators(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			cases := []struct {
				args string
				want []int
			}{
				{`{"filter": {"status": "Приём документов"}}`, []int{201, 101, 102}},
				{`{"filter": {"status": {"in": ["тестирование", "closed"]}}}`, []int{103, 202}},
				{`{"filter": {"deadline": {"between": ["today", "+7d"]}}}`, []int{201, 101}},
				{`{"filter": {"budget": {"is_null": true}}}`, []int{201}},
				{`{"filter": {"title": {"search": "глав спец"}}}`, []int{101}},
				{`{"filter": {"or": [{"title": {"contains": "юрист"}}, {"budget": {"gte": 90000}}]}}`, []int{103, 301}},
				{`{"filter": {"not": {"status": "приём документов"}}}`, []int{103, 301, 202}},
				{`{"filter": {"days_left": {"lt": 0}}}`, []int{103, 301}},
				{`{"filter": {"state.name": {"contains": "эконом"}}}`, []int{201, 202}},
			}
			for _, c := range cases {
				got := run(t, e, admin, "selection", c.args)
				if !slices.Equal(ids(got), c.want) {
					t.Errorf("%s: %v, ждали %v", c.args, ids(got), c.want)
				}
			}
		})
	}
}

func TestDictionaryErrors(t *testing.T) {
	e := envs(t)[0]
	// «заверш» подходит к двум значениям
	ae := runErr(t, e, admin, "selection", `{"filter": {"status": "заверш"}}`)
	if ae.Reason != apierr.ReasonAmbiguousValue || len(ae.Details.Candidates) != 2 {
		t.Fatalf("неоднозначно: %+v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"filter": {"status": "черновик"}}`)
	if ae.Reason != apierr.ReasonValueNotFound || len(ae.Details.Candidates) == 0 {
		t.Fatalf("не найдено: %+v", ae)
	}
}

func TestExactLabelIsNotAmbiguous(t *testing.T) {
	e := envs(t)[0]
	got := run(t, e, admin, "selection", `{"filter": {"status": "завершён"}}`)
	if !slices.Equal(ids(got), []int{103}) {
		t.Fatalf("точное название: %v", ids(got))
	}
}

func TestRelationFilters(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			cases := []struct {
				args string
				want []int
			}{
				{`{"filter": {"candidates": {"any": {"result": "не прошёл"}}}}`, []int{201, 101}},
				{`{"filter": {"candidates": {"none": {}}}}`, []int{103, 202}},
				{`{"filter": {"candidates": {"count": {"gt": 10}}}}`, []int{101}},
				{`{"filter": {"candidates": {"count": {"lt": 2}}}}`, []int{103, 301, 201, 202}},
				{`{"filter": {"state": {"any": {"name": {"contains": "юстиц"}}}}}`, []int{301}},
			}
			for _, c := range cases {
				got := run(t, e, admin, "selection", c.args)
				if !slices.Equal(ids(got), c.want) {
					t.Errorf("%s: %v, ждали %v", c.args, ids(got), c.want)
				}
			}
		})
	}
}

func TestExpandMany(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			e.store.Reset()
			got := run(t, e, finUser, "selection", `{"fields": ["title"], "expand": {"candidates": {"fields": ["fio", "result"], "sort": ["-score"], "limit": 3}}}`)
			byID := map[int]map[string]any{}
			for _, it := range items(got) {
				byID[int(it["id"].(float64))] = it
			}
			c101 := byID[101]["candidates"].(map[string]any)
			if c101["total"].(float64) != 12 || c101["truncated"] != true || len(c101["items"].([]any)) != 3 {
				t.Fatalf("expand 101: %v", c101)
			}
			top := c101["items"].([]any)[0].(map[string]any)
			if top["fio"] != "Кандидат 12" {
				t.Fatalf("сортировка в expand: %v", top)
			}
			c103 := byID[103]["candidates"].(map[string]any)
			if c103["total"].(float64) != 0 || len(c103["items"].([]any)) != 0 {
				t.Fatalf("без кандидатов: %v", c103)
			}
			// одна выборка кандидатов на всех родителей, а не по одной на каждого (N+1)
			n := 0
			for _, r := range e.store.Requests {
				if r.Entity == "candidate" {
					n++
				}
			}
			if e.name == "full" && n != 1 {
				t.Fatalf("кандидатов просили %d раз, ждали 1", n)
			}

			counts := run(t, e, finUser, "selection", `{"fields": ["title"], "ids": [101, 102], "expand": {"candidates": {"limit": 0}}}`)
			for _, it := range items(counts) {
				c := it["candidates"].(map[string]any)
				if len(c["items"].([]any)) != 0 || c["total"].(float64) == 0 {
					t.Fatalf("limit 0 — только total: %v", c)
				}
			}
		})
	}
}

func TestAggregate(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			got := run(t, e, admin, "selection", `{"aggregate": {"group_by": ["state.name"], "metrics": {"count": true, "sum": ["budget"]}}}`)
			groups := got["groups"].([]any)
			first := groups[0].(map[string]any)
			if first["key"].(map[string]any)["state.name"] != "Министерство финансов" || first["count"].(float64) != 3 || first["sum_budget"].(float64) != 180000 {
				t.Fatalf("группа: %v", first)
			}
			if got["total_groups"].(float64) != 3 {
				t.Fatalf("total_groups: %v", got)
			}
			byStatus := run(t, e, finUser, "selection", `{"aggregate": {"group_by": ["status", {"field": "deadline", "by": "month"}]}}`)
			g := byStatus["groups"].([]any)[0].(map[string]any)
			if g["key"].(map[string]any)["status"] != "приём документов" || g["key"].(map[string]any)["deadline"] != "2026-12" || g["count"].(float64) != 2 {
				t.Fatalf("подсчёт в области видимости, названия справочника, шаг месяца: %v", g)
			}
			ae := runErr(t, e, admin, "selection", `{"aggregate": {"group_by": ["title"]}}`)
			if ae.Reason != apierr.ReasonFieldNotGroupable {
				t.Fatalf("негруппируемое поле: %v", ae)
			}
		})
	}
}

func TestRowScopeEverywhere(t *testing.T) {
	for _, e := range envs(t) {
		t.Run(e.name, func(t *testing.T) {
			// кандидаты чужих госорганов не видны ни списком, ни подсчётом, ни через фильтр связи
			got := run(t, e, finUser, "candidate", `{"limit": 100}`)
			if got["total"].(float64) != 14 {
				t.Fatalf("кандидаты своего госоргана: %v", got["total"])
			}
			agg := run(t, e, finUser, "candidate", `{"aggregate": {}}`)
			if agg["groups"].([]any)[0].(map[string]any)["count"].(float64) != 14 {
				t.Fatalf("подсчёт без чужих: %v", agg)
			}
			sel := run(t, e, finUser, "selection", `{"filter": {"candidates": {"any": {"fio": {"contains": "Жумабаев"}}}}}`)
			if len(ids(sel)) != 0 {
				t.Fatalf("фильтр через связь не выдаёт чужое: %v", ids(sel))
			}
			nobody := caller.Caller{User: &caller.User{ID: "x"}}
			if n := run(t, e, nobody, "selection", `{}`); n["total"].(float64) != 0 {
				t.Fatalf("без госорганов — ничего: %v", n)
			}
			// суперроль клиента: все строки без ролей и атрибутов; поля по-прежнему решает их политика
			super := caller.Caller{User: &caller.User{ID: "s", Super: true}}
			all := run(t, e, admin, "candidate", `{"limit": 100}`)["total"]
			if got := run(t, e, super, "candidate", `{"limit": 100}`); got["total"] != all {
				t.Fatalf("суперроль видит все строки: %v из %v", got["total"], all)
			}
			if err := runErr(t, e, super, "candidate", `{"fields": ["pin"]}`); err.Code != apierr.PermissionDenied {
				t.Fatalf("скрытое поле суперроли само не открывается: %v", err)
			}
			anon := runErr(t, e, caller.Caller{}, "selection", `{}`)
			if anon.Code != apierr.PermissionDenied {
				t.Fatalf("без человека — нет доступа: %v", anon)
			}
		})
	}
}

func TestFieldVisibility(t *testing.T) {
	e := envs(t)[0]
	for _, args := range []string{
		`{"fields": ["fio", "pin"]}`,
		`{"filter": {"pin": "20101990001001"}}`,
		`{"sort": ["pin"]}`,
		`{"filter": {"phone": {"contains": "555"}}}`,
	} {
		ae := runErr(t, e, finUser, "candidate", args)
		if ae.Code != apierr.PermissionDenied || ae.Reason != apierr.ReasonForbiddenField {
			t.Fatalf("%s: %v", args, ae)
		}
	}
	got := run(t, e, finUser, "candidate", `{"fields": ["fio", "phone"], "ids": [1001]}`)
	if p := items(got)[0]["phone"]; p != "+99****001" {
		t.Fatalf("маска телефона: %v", p)
	}
	got = run(t, e, finUser, "candidate", `{"filter": {"phone": {"is_null": false}}, "limit": 1}`)
	if len(ids(got)) != 1 {
		t.Fatal("по маскированному полю можно is_null")
	}
	res, err := e.eng.Query(context.Background(), admin, "candidate", []byte(`{"fields": ["pin"], "ids": [1001]}`))
	if err != nil || res.Classification != schema.DSP {
		t.Fatalf("админ видит ПИН, гриф ответа — dsp: %v %v", err, res)
	}
	// поля по умолчанию: недоступный ПИН просто не показывается
	def := run(t, e, finUser, "candidate", `{"limit": 1}`)
	if _, ok := items(def)[0]["pin"]; ok {
		t.Fatalf("ПИН в полях по умолчанию: %v", items(def)[0])
	}
}

func TestValidationErrors(t *testing.T) {
	e := envs(t)[0]
	ae := runErr(t, e, admin, "selection", `{"fields": ["titel"]}`)
	if ae.Reason != apierr.ReasonUnknownField || !slices.Contains(ae.Details.FieldViolations[0].Suggestions, "title") {
		t.Fatalf("неизвестное поле с подсказкой: %+v", ae.Details)
	}
	ae = runErr(t, e, admin, "selection", `{"limitt": 5}`)
	if ae.Reason != apierr.ReasonInvalidRequest {
		t.Fatalf("неизвестный параметр: %v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"filter": {"title": {"gt": 5}}}`)
	if ae.Reason != apierr.ReasonInvalidOperator {
		t.Fatalf("оператор не к типу: %v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"filter": {"deadline": "вчера-позавчера"}}`)
	if ae.Reason != apierr.ReasonInvalidValue {
		t.Fatalf("плохая дата: %v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"limit": 1000}`)
	if ae.Reason != apierr.ReasonInvalidValue {
		t.Fatalf("limit сверх предела: %v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"expand": {"candidates": {"limit": 20}}, "limit": 100}`)
	if ae.Reason != apierr.ReasonQueryTooComplex {
		t.Fatalf("оценка строк: %v", ae)
	}
	ae = runErr(t, e, admin, "candidate", `{"expand": {"selection": {"expand": {"candidates": {"expand": {"selection": {}}}}}}}`)
	if ae.Reason != apierr.ReasonQueryTooComplex {
		t.Fatalf("глубина expand: %v", ae)
	}
	ae = runErr(t, e, admin, "selection", `{"fields": ["title"], "aggregate": {}}`)
	if ae.Code != apierr.InvalidArgument {
		t.Fatalf("aggregate с fields: %v", ae)
	}
}

func TestBudget(t *testing.T) {
	store := memsource.New(memsource.Full())
	fill(store)
	reg := registry(store)
	reg.Limits.ResponseBudget = 900
	eng, err := query.NewEngine(reg, []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	eng.Now = func() time.Time { return now }
	res, err := eng.Query(context.Background(), admin, "selection", []byte(`{"limit": 6, "fields": ["title"], "expand": {"candidates": {"fields": ["fio"], "limit": 10}}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Body)
	if n := len([]rune(string(b))); n > 900 {
		t.Fatalf("ответ %d символов при бюджете 900", n)
	}
	// верхний список целиком, урезан вложенный — помечен у себя
	if res.Body["truncated"] != false || !res.Stats.Truncated || !strings.Contains(string(b), `"total":12,"truncated":true`) {
		t.Fatalf("обрезка помечена: %s", b)
	}
	reg.Limits.ResponseBudget = 50
	_, err = eng.Query(context.Background(), admin, "selection", []byte(`{"limit": 1}`))
	var ae *apierr.Error
	if !errors.As(err, &ae) || ae.Reason != apierr.ReasonResultTooLarge {
		t.Fatalf("одна запись не помещается: %v", err)
	}
}

func TestRegistryValidate(t *testing.T) {
	store := memsource.New(memsource.Full())
	reg := schema.NewRegistry().Add(&schema.Entity{Name: "x", Key: "id", Source: store, Tool: "x_query",
		Fields:    []schema.Field{{Name: "id", Type: schema.Integer}, {Name: "s", Type: schema.Enum}},
		Relations: []schema.Relation{{Name: "y", Target: "nope", Cardinality: schema.One, LocalKey: "id", TargetKey: "id"}}})
	reg.RequireRowPolicy = true
	err := reg.Validate()
	for _, want := range []string{"Dictionary", "nope", "Title", "Rows"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("ждали ошибку про %s: %v", want, err)
		}
	}
}
