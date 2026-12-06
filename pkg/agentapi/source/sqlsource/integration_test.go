package sqlsource_test

// Интеграционные тесты на настоящих базах. Запускаются, если заданы DSN:
//
//	AGENTAPI_TEST_PG_DSN=postgres://test:test@127.0.0.1:55432/test?sslmode=disable
//	AGENTAPI_TEST_MYSQL_DSN=test:test@tcp(127.0.0.1:53306)/test?parseTime=true
//
// Таблицы создаются и удаляются тестом. Базу берите пустую, только для тестов.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/policy"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sourcetest"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sqlsource"
)

type database struct {
	name    string
	db      *sql.DB
	dialect sqlsource.Dialect
	ddl     map[string]string // типы столбцов
}

func databases(t *testing.T) []database {
	var out []database
	if dsn := os.Getenv("AGENTAPI_TEST_PG_DSN"); dsn != "" {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, database{"postgres", db, sqlsource.Postgres, map[string]string{
			"int": "BIGINT", "num": "DOUBLE PRECISION", "text": "TEXT", "date": "DATE", "bool": "BOOLEAN"}})
	}
	if dsn := os.Getenv("AGENTAPI_TEST_MYSQL_DSN"); dsn != "" {
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, database{"mysql", db, sqlsource.MySQL, map[string]string{
			"int": "BIGINT", "num": "DOUBLE", "text": "VARCHAR(255)", "date": "DATE", "bool": "BOOLEAN"}})
	}
	if len(out) == 0 {
		t.Skip("нет AGENTAPI_TEST_PG_DSN / AGENTAPI_TEST_MYSQL_DSN")
	}
	return out
}

type column struct{ name, kind string }

func createTable(t *testing.T, d database, name string, cols []column, recs []expr.Record) {
	t.Helper()
	ctx := context.Background()
	q := d.dialect.Quote
	if _, err := d.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+q(name)); err != nil {
		t.Fatal(err)
	}
	defs := make([]string, len(cols))
	names := make([]string, len(cols))
	marks := make([]string, len(cols))
	for i, c := range cols {
		defs[i] = q(c.name) + " " + d.ddl[c.kind]
		names[i] = q(c.name)
		marks[i] = d.dialect.Placeholder(i + 1)
	}
	if _, err := d.db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE %s (%s)", q(name), strings.Join(defs, ", "))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+q(name)) })
	ins := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", q(name), strings.Join(names, ", "), strings.Join(marks, ", "))
	for _, r := range recs {
		args := make([]any, len(cols))
		for i, c := range cols {
			args[i] = r[c.name]
		}
		if _, err := d.db.ExecContext(ctx, ins, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConformance(t *testing.T) {
	for _, d := range databases(t) {
		t.Run(d.name, func(t *testing.T) {
			sourcetest.Run(t, func(t *testing.T, recs []expr.Record) source.Source {
				createTable(t, d, "conformance", []column{
					{"id", "int"}, {"name", "text"}, {"score", "num"}, {"day", "date"}, {"flag", "bool"}, {"group_id", "int"},
				}, recs)
				src := sqlsource.New(d.db, d.dialect)
				src.Map(&schema.Entity{Name: sourcetest.Entity, Key: "id", Fields: []schema.Field{
					{Name: "id", Type: schema.Integer}, {Name: "name", Type: schema.String}, {Name: "score", Type: schema.Number},
					{Name: "day", Type: schema.Date}, {Name: "flag", Type: schema.Bool}, {Name: "group_id", Type: schema.Integer},
				}}, "conformance", nil)
				return src
			})
		})
	}
}

// --- сравнение с источником в памяти: один и тот же ответ движка ---

func day(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }

var (
	states = []expr.Record{
		{"id": int64(1), "name": "Министерство финансов"},
		{"id": int64(2), "name": "Министерство экономики"},
		{"id": int64(3), "name": "Министерство юстиции"},
	}
	selections = []expr.Record{
		{"id": int64(101), "state_id": int64(1), "title": "Главный специалист", "status": "accepting", "deadline": day(10), "budget": 50000.0},
		{"id": int64(102), "state_id": int64(1), "title": "Ведущий специалист", "status": "accepting", "deadline": day(20), "budget": 40000.0},
		{"id": int64(103), "state_id": int64(1), "title": "Начальник отдела", "status": "closed", "deadline": day(1), "budget": 90000.0},
		{"id": int64(201), "state_id": int64(2), "title": "Главный экономист", "status": "accepting", "deadline": day(9), "budget": nil},
		{"id": int64(202), "state_id": int64(2), "title": "Аналитик", "status": "testing", "deadline": day(15), "budget": 30000.0},
		{"id": int64(301), "state_id": int64(3), "title": "Юрист", "status": "closed", "deadline": day(3), "budget": 45000.0},
	}
)

func candidates() []expr.Record {
	var out []expr.Record
	n := int64(1000)
	for _, s := range selections {
		sid := s["id"].(int64)
		for i := range int(sid % 7) {
			n++
			result := "допущен"
			if i%3 == 2 {
				result = "не прошёл"
			}
			out = append(out, expr.Record{"id": n, "selection_id": sid, "fio": fmt.Sprintf("Кандидат Ёлкин %d", n),
				"result": result, "score": float64(n % 10), "active": i%2 == 0})
		}
	}
	return out
}

func domain(src source.Source, mapTable func(e *schema.Entity, table string)) *schema.Registry {
	reg := schema.NewRegistry()
	reg.Limits.ResponseBudget = 1 << 20
	st := &schema.Entity{Name: "state", Key: "id", Source: src, Fields: []schema.Field{
		{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
		{Name: "name", Type: schema.String, Filterable: true, Sortable: true, Groupable: true},
	}}
	sel := &schema.Entity{Name: "selection", Tool: "selections_query", Title: "Конкурсы", Description: "Конкурсы.", Key: "id", Source: src,
		Fields: []schema.Field{
			{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
			{Name: "title", Type: schema.String, Filterable: true, Sortable: true, Searchable: true},
			{Name: "status", Type: schema.Enum, Filterable: true, Groupable: true, Dictionary: schema.Values(
				"accepting", "приём документов", "testing", "тестирование", "closed", "завершён")},
			{Name: "state_id", Type: schema.Integer, Filterable: true, Groupable: true},
			{Name: "deadline", Type: schema.Date, Filterable: true, Sortable: true, Groupable: true},
			{Name: "budget", Type: schema.Number, Filterable: true, Sortable: true},
		},
		Relations: []schema.Relation{
			{Name: "state", Target: "state", Cardinality: schema.One, LocalKey: "state_id", TargetKey: "id"},
			{Name: "candidates", Target: "candidate", Cardinality: schema.Many, LocalKey: "id", TargetKey: "selection_id"},
		},
		DefaultSort: []string{"deadline"},
		Rows:        policy.UnlessRole(policy.InAttr("state_id", "state_ids"), "admin"),
	}
	cand := &schema.Entity{Name: "candidate", Tool: "candidates_query", Title: "Кандидаты", Description: "Кандидаты.", Key: "id", Source: src,
		Fields: []schema.Field{
			{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
			{Name: "selection_id", Type: schema.Integer, Filterable: true, Groupable: true},
			{Name: "fio", Type: schema.String, Filterable: true, Sortable: true, Searchable: true},
			{Name: "result", Type: schema.String, Filterable: true, Groupable: true},
			{Name: "score", Type: schema.Number, Filterable: true, Sortable: true},
			{Name: "active", Type: schema.Bool, Filterable: true, Groupable: true},
		},
		Relations: []schema.Relation{{Name: "selection", Target: "selection", Cardinality: schema.One, LocalKey: "selection_id", TargetKey: "id"}},
		Rows: policy.UnlessRole(policy.RowFunc(func(_ context.Context, c caller.Caller, _ string) (expr.Node, error) {
			ids, _ := c.User.Attrs["state_ids"].([]any)
			return expr.Rel{Relation: "selection", Target: "selection", LocalKey: "selection_id", TargetKey: "id",
				Quant: expr.Any, Filter: expr.Cmp{Field: "state_id", Op: expr.In, Value: ids}, TargetSource: src}, nil
		}), "admin"),
	}
	reg.Add(st, sel, cand)
	if mapTable != nil {
		mapTable(st, "states")
		mapTable(sel, "selections")
		mapTable(cand, "candidates")
	}
	return reg
}

func engine(t *testing.T, reg *schema.Registry) *query.Engine {
	eng, err := query.NewEngine(reg, []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	eng.Now = func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) }
	eng.Location = time.UTC
	return eng
}

func TestSameAsMemory(t *testing.T) {
	cands := candidates()
	mem := memsource.New(memsource.Full())
	mem.Put("state", states...).Put("selection", selections...).Put("candidate", cands...)
	want := engine(t, domain(mem, nil))

	users := map[string]caller.Caller{
		"admin": {User: &caller.User{ID: "a", Roles: []string{"admin"}}},
		"fin":   {User: &caller.User{ID: "f", Attrs: map[string]any{"state_ids": []any{int64(1), int64(3)}}}},
	}
	cases := []struct{ entity, args string }{
		{"selection", `{}`},
		{"selection", `{"limit": 100, "sort": ["-budget"]}`},
		{"selection", `{"fields": ["title", "state.name", "budget"], "filter": {"status": {"in": ["приём документов", "завершён"]}}}`},
		{"selection", `{"filter": {"or": [{"title": {"contains": "СПЕЦ"}}, {"not": {"budget": {"gte": 45000}}}]}}`},
		{"selection", `{"filter": {"title": {"search": "глав спец"}}}`},
		{"selection", `{"filter": {"deadline": {"between": ["2026-12-05", "+10d"]}, "budget": {"is_null": false}}}`},
		{"selection", `{"filter": {"budget": {"ne": 50000}}}`},
		{"selection", `{"filter": {"not": {"budget": 50000}}}`},
		{"selection", `{"filter": {"candidates": {"any": {"result": "не прошёл"}}}}`},
		{"selection", `{"filter": {"candidates": {"none": {}}}}`},
		{"selection", `{"filter": {"candidates": {"count": {"gte": 3}}}}`},
		{"selection", `{"filter": {"state.name": {"starts_with": "министерство ю"}}}`},
		{"selection", `{"fields": ["title"], "expand": {"candidates": {"fields": ["fio", "active"], "sort": ["-score"], "limit": 2}}}`},
		{"selection", `{"limit": 2, "sort": ["-budget"]}`},
		{"selection", `{"aggregate": {"group_by": ["status"], "metrics": {"count": true, "sum": ["budget"], "avg": ["budget"], "max": ["deadline"]}}}`},
		{"selection", `{"aggregate": {"group_by": [{"field": "deadline", "by": "week"}]}}`},
		{"selection", `{"aggregate": {"group_by": [{"field": "deadline", "by": "quarter"}, "state_id"], "metrics": {"count_distinct": ["status"]}}}`},
		{"candidate", `{"limit": 100, "sort": ["-score", "fio"]}`},
		{"candidate", `{"filter": {"fio": {"search": "елкин"}, "active": true}, "limit": 100}`},
		{"candidate", `{"aggregate": {"group_by": ["result", "active"]}}`},
		{"candidate", `{"aggregate": {"group_by": ["selection.state_id"]}}`},
	}

	for _, d := range databases(t) {
		t.Run(d.name, func(t *testing.T) {
			createTable(t, d, "states", []column{{"id", "int"}, {"name", "text"}}, states)
			createTable(t, d, "selections", []column{{"id", "int"}, {"state_id", "int"}, {"title", "text"}, {"status", "text"},
				{"deadline", "date"}, {"budget", "num"}}, selections)
			createTable(t, d, "candidates", []column{{"id", "int"}, {"selection_id", "int"}, {"fio", "text"}, {"result", "text"},
				{"score", "num"}, {"active", "bool"}}, cands)
			log := &logQuerier{db: d.db}
			src := sqlsource.New(log, d.dialect)
			got := engine(t, domain(src, func(e *schema.Entity, table string) { src.Map(e, table, nil) }))

			// права через связь и фильтр через связь — одним запросом с EXISTS, подсчёт — GROUP BY в базе
			log.queries = nil
			body(t, got, users["fin"], "selection", `{"filter": {"candidates": {"any": {"result": "не прошёл"}}}, "aggregate": {"group_by": ["status"]}}`)
			if len(log.queries) != 2 || !strings.Contains(log.queries[1], "EXISTS") || !strings.Contains(log.queries[1], "GROUP BY") {
				t.Errorf("ждали COUNT групп и один GROUP BY с EXISTS: %q", log.queries)
			}
			log.queries = nil
			body(t, got, users["fin"], "candidate", `{"limit": 5}`)
			if len(log.queries) != 2 || !strings.Contains(log.queries[1], "EXISTS") {
				t.Errorf("кандидаты с правами через конкурс — total и страница: %q", log.queries)
			}

			for _, c := range cases {
				for who, u := range users {
					w := body(t, want, u, c.entity, c.args)
					g := body(t, got, u, c.entity, c.args)
					if w != g {
						t.Errorf("%s %s %s\n память: %s\n база:   %s", who, c.entity, c.args, w, g)
					}
				}
			}
			// листание до конца курсором
			for who, u := range users {
				if w, g := pages(t, want, u), pages(t, got, u); w != g {
					t.Errorf("%s: страницы\n память: %s\n база:   %s", who, w, g)
				}
			}
		})
	}
}

type logQuerier struct {
	db      *sql.DB
	queries []string
}

func (l *logQuerier) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	l.queries = append(l.queries, q)
	return l.db.QueryContext(ctx, q, args...)
}

func body(t *testing.T, e *query.Engine, c caller.Caller, entity, args string) string {
	t.Helper()
	res, err := e.Query(context.Background(), c, entity, []byte(args))
	if err != nil {
		return "ошибка: " + err.Error()
	}
	delete(res.Body, "next_cursor") // курсор — непрозрачный, сравниваем страницы отдельно
	b, _ := json.Marshal(res.Body)
	return string(b)
}

func pages(t *testing.T, e *query.Engine, c caller.Caller) string {
	var all []any
	args := `{"limit": 4, "sort": ["-score"], "fields": ["fio"]}`
	for range 20 {
		res, err := e.Query(context.Background(), c, "candidate", []byte(args))
		if err != nil {
			return "ошибка: " + err.Error()
		}
		for _, it := range res.Body["items"].([]map[string]any) {
			all = append(all, it["id"])
		}
		next, _ := res.Body["next_cursor"].(string)
		if next == "" {
			break
		}
		args = fmt.Sprintf(`{"limit": 4, "sort": ["-score"], "fields": ["fio"], "cursor": %q}`, next)
	}
	b, _ := json.Marshal(all)
	return string(b)
}
