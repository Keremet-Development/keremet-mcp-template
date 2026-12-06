package restsource_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/restsource"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sourcetest"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// api — Laravel-подобный /api/items поверх данных в памяти: ?id=&ids=1,2&flag=&q=&score_from=&sort=-score,id&page=&per_page=
func api(t *testing.T, recs []expr.Record, calls *[]string) *httptest.Server {
	store := memsource.New(memsource.Full()).Put("items", recs...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer user-token" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"message":"Unauthenticated."}`))
			return
		}
		*calls = append(*calls, r.URL.RawQuery)
		q := r.URL.Query()
		var f []expr.Node
		num := func(s string) any {
			n, _ := strconv.ParseInt(s, 10, 64)
			return n
		}
		if v := q.Get("id"); v != "" {
			f = append(f, expr.Cmp{Field: "id", Op: expr.Eq, Value: num(v)})
		}
		if v := q.Get("ids"); v != "" {
			var ids []any
			for _, s := range strings.Split(v, ",") {
				ids = append(ids, num(s))
			}
			f = append(f, expr.Cmp{Field: "id", Op: expr.In, Value: ids})
		}
		if v := q.Get("flag"); v != "" {
			f = append(f, expr.Cmp{Field: "flag", Op: expr.Eq, Value: v == "true"})
		}
		if v := q.Get("q"); v != "" {
			f = append(f, expr.Cmp{Field: "name", Op: expr.Contains, Value: v})
		}
		if v := q.Get("score_from"); v != "" {
			x, _ := strconv.ParseFloat(v, 64)
			f = append(f, expr.Cmp{Field: "score", Op: expr.Gte, Value: x})
		}
		var sort []source.SortKey
		for _, k := range strings.Split(q.Get("sort"), ",") {
			if k != "" {
				sort = append(sort, source.SortKey{Field: strings.TrimPrefix(k, "-"), Desc: strings.HasPrefix(k, "-")})
			}
		}
		per, _ := strconv.Atoi(q.Get("per_page"))
		page, _ := strconv.Atoi(q.Get("page"))
		per = min(max(per, 1), 2) // как настоящий API: не больше 2 за раз
		res, _ := store.Fetch(r.Context(), caller.Caller{}, source.Request{Entity: "items", Filter: expr.Conj(f...), Sort: sort,
			Limit: per, Offset: (max(page, 1) - 1) * per, WithTotal: true})
		data := make([]map[string]any, len(res.Records))
		for i, rec := range res.Records {
			m := map[string]any{}
			for k, v := range rec {
				if tm, ok := v.(time.Time); ok {
					v = tm.Format("2006-01-02")
				}
				m[k] = v
			}
			// group_id отдаётся вложенным объектом
			m["group"] = map[string]any{"id": m["group_id"]}
			delete(m, "group_id")
			data[i] = m
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{"total": *res.Total}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

var user = caller.Caller{User: &caller.User{ID: "1"}, Token: "user-token"}

func endpoint() restsource.Endpoint {
	return restsource.Endpoint{
		Path: "items",
		Filters: []restsource.Filter{
			{Field: "id", Op: expr.Eq, Param: "id"},
			{Field: "id", Op: expr.In, Param: "ids"},
			{Field: "flag", Op: expr.Eq, Param: "flag"},
			{Field: "name", Op: expr.Contains, Param: "q"},
			{Field: "score", Op: expr.Gte, Param: "score_from"},
		},
		Sort:   &restsource.Sort{Param: "sort", Fields: []string{"id", "score"}, Multi: true},
		Paging: restsource.Paging{Page: "page", PerPage: "per_page", MaxLimit: 2},
		Items:  "data", Total: "meta.total",
		Fields: map[string]string{"group_id": "group.id"},
	}
}

func entity(src source.Source) *schema.Entity {
	return &schema.Entity{Name: sourcetest.Entity, Tool: "items_query", Title: "Записи", Description: "Записи.", Key: "id", Source: src,
		Fields: []schema.Field{
			{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
			{Name: "name", Type: schema.String, Filterable: true, Searchable: true, Sortable: true},
			{Name: "score", Type: schema.Number, Filterable: true, Sortable: true},
			{Name: "day", Type: schema.Date, Filterable: true, Sortable: true},
			{Name: "flag", Type: schema.Bool, Filterable: true},
			{Name: "group_id", Type: schema.Integer, Filterable: true, Groupable: true},
		}}
}

func TestConformance(t *testing.T) {
	sourcetest.Run(t, func(t *testing.T, recs []expr.Record) source.Source {
		var calls []string
		srv := api(t, recs, &calls)
		src := restsource.New(&upstream.Client{BaseURL: srv.URL + "/api", Auth: upstream.Forward{}})
		src.Map(entity(src), endpoint())
		return &withUser{src}
	})
}

// withUser — sourcetest зовёт без человека, а API требует токен.
type withUser struct{ *restsource.Source }

func (w *withUser) Fetch(ctx context.Context, _ caller.Caller, r source.Request) (source.Page, error) {
	return w.Source.Fetch(ctx, user, r)
}

func TestEngineOverREST(t *testing.T) {
	var calls []string
	srv := api(t, sourcetest.Fixtures(), &calls)
	src := restsource.New(&upstream.Client{BaseURL: srv.URL + "/api", Auth: upstream.Forward{}})
	ent := entity(src)
	src.Map(ent, endpoint())
	reg := schema.NewRegistry().Add(ent)
	eng, err := query.NewEngine(reg, []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(body map[string]any) []int64 {
		var out []int64
		for _, it := range body["items"].([]map[string]any) {
			out = append(out, it["id"].(int64))
		}
		return out
	}
	// поиск API не умеет: движок листает страницы по 2 и фильтрует сам; сортировку отдаёт API
	calls = nil
	res, err := eng.Query(context.Background(), user, "conformance", []byte(`{"filter": {"name": {"search": "асан"}, "flag": true}, "sort": ["-score"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(res.Body); !slices.Equal(got, []int64{1, 5}) {
		t.Fatalf("поиск в памяти: %v", got)
	}
	if !strings.Contains(calls[0], "flag=true") || !strings.Contains(calls[0], "sort=-score%2Cid") {
		t.Fatalf("флаг и сортировка ушли в API: %v", calls)
	}
	// выборка по ключам — одним запросом ids=…
	calls = nil
	res, err = eng.Query(context.Background(), user, "conformance", []byte(`{"ids": [2, 4], "fields": ["name", "group_id", "day"]}`))
	if err != nil {
		t.Fatal(err)
	}
	it := res.Body["items"].([]map[string]any)[0]
	if it["group_id"] != int64(10) || it["day"] != "2026-12-02" || len(calls) != 1 || !strings.Contains(calls[0], "ids=2%2C4") {
		t.Fatalf("ids и вложенное поле: %v %v", it, calls)
	}
	// чужой токен — 401 системы → UNAUTHENTICATED
	_, err = eng.Query(context.Background(), caller.Caller{User: &caller.User{ID: "1"}, Token: "bad"}, "conformance", []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "UNAUTHENTICATED") {
		t.Fatalf("401: %v", err)
	}
}
