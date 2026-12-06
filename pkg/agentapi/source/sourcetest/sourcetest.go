// Package sourcetest — обязательные тесты для любого источника: он честно выполняет объявленные
// возможности (принцип подстановки). Подключение в тесте источника:
//
//	sourcetest.Run(t, func(t *testing.T, recs []expr.Record) source.Source {
//		// положить recs в свою сущность sourcetest.Entity (поля id, name, score, day, flag, group_id) и вернуть источник
//	})
package sourcetest

import (
	"context"
	"slices"
	"testing"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// Entity — имя сущности, на которой идут проверки.
const Entity = "conformance"

// Fixtures — записи для проверок: id 1..6.
func Fixtures() []expr.Record {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	return []expr.Record{
		{"id": int64(1), "name": "Асанов Бакыт", "score": 4.5, "day": day(1), "flag": true, "group_id": int64(10)},
		{"id": int64(2), "name": "Бакиева Айгуль", "score": 3.0, "day": day(2), "flag": false, "group_id": int64(10)},
		{"id": int64(3), "name": "Исаев Марат", "score": nil, "day": day(3), "flag": true, "group_id": int64(20)},
		{"id": int64(4), "name": "Жумабаев Эрлан", "score": 5.0, "day": day(4), "flag": false, "group_id": int64(20)},
		{"id": int64(5), "name": "Асанова Нурия", "score": 2.0, "day": day(5), "flag": true, "group_id": nil},
		{"id": int64(6), "name": "Токтогулов Азамат", "score": 4.0, "day": day(6), "flag": false, "group_id": int64(30)},
	}
}

// Factory — источник с этими записями в сущности Entity.
type Factory func(t *testing.T, recs []expr.Record) source.Source

// Run проверяет каждую объявленную возможность.
func Run(t *testing.T, newSource Factory) {
	ctx := context.Background()
	src := newSource(t, Fixtures())
	caps := src.Capabilities(Entity)
	ids := func(t *testing.T, r source.Request) []int64 {
		t.Helper()
		r.Entity = Entity
		if r.Fields == nil {
			r.Fields = []string{"id"}
		}
		// источник с MaxLimit отдаёт меньше и More: дочитываем смещением (как движок)
		want := r.Limit
		var out []int64
		for {
			page, err := src.Fetch(ctx, caller.Caller{}, r)
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			for _, rec := range page.Records {
				n, _ := expr.Number(rec["id"])
				out = append(out, int64(n))
			}
			if caps.MaxLimit == 0 || !page.More || !caps.Offset || len(out) >= want || len(page.Records) == 0 {
				break
			}
			r.Offset += len(page.Records)
			r.Limit = want - len(out)
		}
		return out
	}
	sortByID := []source.SortKey{{Field: "id"}}
	all := ids(t, source.Request{Limit: 100, Sort: sortIf(caps, sortByID)})
	if len(all) != 6 {
		t.Fatalf("без фильтра — 6 записей, а %v", all)
	}

	filters := []struct {
		name string
		n    expr.Node
		want []int64
	}{
		{"eq", expr.Cmp{Field: "id", Op: expr.Eq, Value: int64(3)}, []int64{3}},
		{"ne", expr.Cmp{Field: "flag", Op: expr.Ne, Value: true}, []int64{2, 4, 6}},
		{"in", expr.Cmp{Field: "id", Op: expr.In, Value: []any{int64(2), int64(5)}}, []int64{2, 5}},
		{"nin", expr.Cmp{Field: "id", Op: expr.Nin, Value: []any{int64(1), int64(2), int64(3)}}, []int64{4, 5, 6}},
		{"gt", expr.Cmp{Field: "score", Op: expr.Gt, Value: 4.0}, []int64{1, 4}},
		{"gte", expr.Cmp{Field: "score", Op: expr.Gte, Value: 4.0}, []int64{1, 4, 6}},
		{"lt", expr.Cmp{Field: "score", Op: expr.Lt, Value: 3.0}, []int64{5}},
		{"lte", expr.Cmp{Field: "score", Op: expr.Lte, Value: 3.0}, []int64{2, 5}},
		{"between", expr.Cmp{Field: "day", Op: expr.Between, Value: []any{
			time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}}, []int64{2, 3, 4}},
		{"contains", expr.Cmp{Field: "name", Op: expr.Contains, Value: "асанов"}, []int64{1, 5}},
		{"starts_with", expr.Cmp{Field: "name", Op: expr.StartsWith, Value: "ис"}, []int64{3}},
		{"is_null", expr.Cmp{Field: "group_id", Op: expr.IsNull, Value: true}, []int64{5}},
		{"is_not_null", expr.Cmp{Field: "score", Op: expr.IsNull, Value: false}, []int64{1, 2, 4, 5, 6}},
	}
	for _, f := range filters {
		t.Run("filter/"+f.name, func(t *testing.T) {
			c := f.n.(expr.Cmp)
			if !caps.SupportsOp(c.Field, c.Op) {
				t.Skipf("оператор %s не объявлен", c.Op)
			}
			got := ids(t, source.Request{Filter: f.n, Limit: 100, Sort: sortIf(caps, sortByID)})
			slices.Sort(got)
			if !slices.Equal(got, f.want) {
				t.Fatalf("%s: %v, ждали %v", f.name, got, f.want)
			}
		})
	}

	t.Run("logic", func(t *testing.T) {
		if !caps.Logic || !caps.SupportsOp("id", expr.Eq) {
			t.Skip("or/not не объявлены")
		}
		n := expr.Or{expr.Cmp{Field: "id", Op: expr.Eq, Value: int64(1)},
			expr.Not{Node: expr.Cmp{Field: "id", Op: expr.Lte, Value: int64(5)}}}
		got := ids(t, source.Request{Filter: n, Limit: 100, Sort: sortIf(caps, sortByID)})
		slices.Sort(got)
		if !slices.Equal(got, []int64{1, 6}) {
			t.Fatalf("or/not: %v", got)
		}
	})

	t.Run("sort", func(t *testing.T) {
		keys := []source.SortKey{{Field: "score", Desc: true}, {Field: "id"}}
		if !caps.SupportsSort(keys) {
			t.Skip("сортировка не объявлена")
		}
		got := ids(t, source.Request{Limit: 100, Sort: keys})
		// NULL — в конце при любом направлении
		if !slices.Equal(got, []int64{4, 1, 6, 2, 5, 3}) {
			t.Fatalf("сортировка по убыванию с NULL в конце: %v", got)
		}
	})

	t.Run("limit", func(t *testing.T) {
		got := ids(t, source.Request{Limit: 2, Sort: sortIf(caps, sortByID)})
		if len(got) != 2 {
			t.Fatalf("limit 2: %v", got)
		}
	})

	t.Run("keyset", func(t *testing.T) {
		if !caps.Keyset || !caps.SupportsSort(sortByID) {
			t.Skip("keyset не объявлен")
		}
		got := ids(t, source.Request{Limit: 2, Sort: sortByID, After: []any{int64(2)}})
		if !slices.Equal(got, []int64{3, 4}) {
			t.Fatalf("после 2: %v", got)
		}
	})

	t.Run("offset", func(t *testing.T) {
		if !caps.Offset {
			t.Skip("offset не объявлен")
		}
		got := ids(t, source.Request{Limit: 2, Offset: 2, Sort: sortIf(caps, sortByID)})
		if len(got) != 2 {
			t.Fatalf("offset 2: %v", got)
		}
		if caps.SupportsSort(sortByID) && !slices.Equal(got, []int64{3, 4}) {
			t.Fatalf("offset 2: %v", got)
		}
	})

	t.Run("total", func(t *testing.T) {
		if !caps.Total {
			t.Skip("total не объявлен")
		}
		page, err := src.Fetch(ctx, caller.Caller{}, source.Request{Entity: Entity, Fields: []string{"id"}, Limit: 1, WithTotal: true,
			Filter: expr.Cmp{Field: "flag", Op: expr.Eq, Value: true}})
		if err != nil {
			t.Fatal(err)
		}
		if page.Total == nil || *page.Total != 3 {
			t.Fatalf("total = %v, ждали 3", page.Total)
		}
	})

	t.Run("fields", func(t *testing.T) {
		page, err := src.Fetch(ctx, caller.Caller{}, source.Request{Entity: Entity, Fields: []string{"id", "name"}, Limit: 1,
			Sort: sortIf(caps, sortByID)})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Records) != 1 || page.Records[0]["name"] == nil {
			t.Fatalf("поля id, name: %v", page.Records)
		}
	})
}

func sortIf(c source.Capabilities, keys []source.SortKey) []source.SortKey {
	if c.SupportsSort(keys) {
		return keys
	}
	return nil
}
