// Package memsource — источник в памяти: для тестов, справочников из кода и примеров.
//
// Возможности настраиваются (Caps): один и тот же набор данных проверяет и путь «источник делает сам»,
// и путь «движок досчитывает в памяти».
package memsource

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// Full — всё, что умеет источник в памяти (кроме соединений).
func Full() source.Capabilities {
	return source.Capabilities{
		Operators: source.AllOperators(),
		Logic:     true,
		Sort:      true,
		Keyset:    true,
		Offset:    true,
		Total:     true,
	}
}

// Store — данные по сущностям.
type Store struct {
	mu   sync.Mutex
	data map[string][]expr.Record
	caps map[string]source.Capabilities
	def  source.Capabilities

	// Requests — что у источника просили (для тестов).
	Requests []source.Request
}

// New — пустое хранилище с возможностями по умолчанию.
func New(def source.Capabilities) *Store {
	return &Store{data: map[string][]expr.Record{}, caps: map[string]source.Capabilities{}, def: def}
}

// Put кладёт записи сущности.
func (s *Store) Put(entity string, recs ...expr.Record) *Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[entity] = append(s.data[entity], recs...)
	return s
}

// SetCaps — свои возможности для сущности.
func (s *Store) SetCaps(entity string, c source.Capabilities) *Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caps[entity] = c
	return s
}

// Reset забывает запросы.
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests = nil
}

// Capabilities реализует source.Source.
func (s *Store) Capabilities(entity string) source.Capabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.caps[entity]; ok {
		return c
	}
	return s.def
}

// Fetch реализует source.Source: делает ровно то, что объявил.
func (s *Store) Fetch(_ context.Context, _ caller.Caller, r source.Request) (source.Page, error) {
	caps := s.Capabilities(r.Entity)
	s.mu.Lock()
	s.Requests = append(s.Requests, r)
	src := s.data[r.Entity]
	s.mu.Unlock()

	if err := check(caps, r); err != nil {
		return source.Page{}, err
	}
	var matched []expr.Record
	for _, rec := range src {
		ok, err := expr.Match(r.Filter, rec)
		if err != nil {
			return source.Page{}, err
		}
		if ok {
			matched = append(matched, rec)
		}
	}
	if len(r.Sort) > 0 {
		slices.SortStableFunc(matched, func(a, b expr.Record) int { return compare(a, b, r.Sort) })
	}
	total := int64(len(matched))
	start := 0
	if r.After != nil {
		start = len(matched)
		for i, rec := range matched {
			if compareAfter(rec, r.After, r.Sort) > 0 {
				start = i
				break
			}
		}
	}
	start = min(start+r.Offset, len(matched))
	end := len(matched)
	if r.Limit >= 0 {
		end = min(start+r.Limit, len(matched))
	}
	if caps.MaxLimit > 0 {
		end = min(end, start+caps.MaxLimit)
	}
	page := source.Page{More: end < len(matched)}
	for _, rec := range matched[start:end] {
		page.Records = append(page.Records, project(rec, r.Fields))
	}
	if r.WithTotal {
		page.Total = &total
	}
	return page, nil
}

// check — запрос в пределах объявленного (иначе движок нарушил договор).
func check(c source.Capabilities, r source.Request) error {
	var bad error
	expr.Walk(r.Filter, func(n expr.Node) bool {
		switch v := n.(type) {
		case expr.Cmp:
			if !c.SupportsOp(v.Field, v.Op) {
				bad = fmt.Errorf("memsource: оператор %s по %s не объявлен", v.Op, v.Field)
			}
		case expr.Or, expr.Not:
			if !c.Logic {
				bad = fmt.Errorf("memsource: or/not не объявлены")
			}
		case expr.Rel:
			bad = fmt.Errorf("memsource: соединений нет")
		}
		return bad == nil
	})
	switch {
	case bad != nil:
		return bad
	case len(r.Sort) > 0 && !c.SupportsSort(r.Sort):
		return fmt.Errorf("memsource: сортировка не объявлена")
	case r.After != nil && !c.Keyset:
		return fmt.Errorf("memsource: keyset не объявлен")
	case r.Offset > 0 && !c.Offset:
		return fmt.Errorf("memsource: offset не объявлен")
	case r.WithTotal && !c.Total:
		return fmt.Errorf("memsource: total не объявлен")
	}
	return nil
}

func project(rec expr.Record, fields []string) expr.Record {
	if len(fields) == 0 {
		return maps.Clone(rec)
	}
	out := make(expr.Record, len(fields))
	for _, f := range fields {
		if v, ok := rec[f]; ok {
			out[f] = v
		}
	}
	return out
}

func compareValue(a, b any, desc bool) int {
	var c int
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1 // NULL — в конце при любом направлении
	case b == nil:
		return -1
	default:
		var ok bool
		if c, ok = expr.Compare(a, b); !ok {
			c = 0
		}
	}
	if desc {
		return -c
	}
	return c
}

func compare(a, b expr.Record, keys []source.SortKey) int {
	for _, k := range keys {
		if c := compareValue(a[k.Field], b[k.Field], k.Desc); c != 0 {
			return c
		}
	}
	return 0
}

func compareAfter(rec expr.Record, after []any, keys []source.SortKey) int {
	for i, k := range keys {
		if i >= len(after) {
			break
		}
		if c := compareValue(rec[k.Field], after[i], k.Desc); c != 0 {
			return c
		}
	}
	return 0
}
