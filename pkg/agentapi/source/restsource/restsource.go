// Package restsource — источник поверх REST API системы (через upstream.Client).
//
// Описывается, какие фильтры, сортировку и страницы понимает эндпоинт списка — движок отдаёт ему ровно это,
// остальное досчитывает в памяти. Пример (Laravel: /api/selections?status=…&state_ids=1,2&sort=-deadline&page=2):
//
//	src := restsource.New(client)
//	src.Map(selection, restsource.Endpoint{
//		Path:    "selections",
//		Filters: []restsource.Filter{{Field: "status", Op: expr.Eq, Param: "status"}, {Field: "state_id", Op: expr.In, Param: "state_ids"}},
//		Sort:    &restsource.Sort{Param: "sort", Fields: []string{"deadline", "id"}},
//		Paging:  restsource.Paging{Page: "page", PerPage: "per_page", MaxLimit: 100},
//		Items:   "data", Total: "meta.total",
//	})
//
// Токен и права — по стратегии upstream.Client (forward, on_behalf, service).
package restsource

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/upstream"
)

// ListStyle — как передать список (in).
type ListStyle int

const (
	// Comma — state_ids=1,2,3.
	Comma ListStyle = iota
	// Repeat — state_id=1&state_id=2.
	Repeat
	// Brackets — state_id[]=1&state_id[]=2 (PHP).
	Brackets
)

// Filter — фильтр, который понимает эндпоинт: поле, оператор, параметр.
type Filter struct {
	Field string
	Op    expr.Op
	Param string
	// List — для in.
	List ListStyle
	// Format — своё представление значения; nil — по типу поля.
	Format func(v any) string
}

// Sort — параметр сортировки: "-deadline,id" (Desc — минус перед полем).
type Sort struct {
	Param  string
	Fields []string
	// Names — имя поля в API, если отличается.
	Names map[string]string
	// Multi — понимает несколько ключей через запятую. Нет — только один (ключ сущности тогда должен быть
	// стабильным порядком по умолчанию в API).
	Multi bool
}

// Paging — как листать.
type Paging struct {
	// Offset и Limit — offset=40&limit=20.
	Offset, Limit string
	// Page и PerPage — page=3&per_page=20; страницы с 1 (ZeroBased — с 0).
	Page, PerPage string
	ZeroBased     bool
	// MaxLimit — больше за раз не отдаёт.
	MaxLimit int
}

// Endpoint — эндпоинт списка сущности.
type Endpoint struct {
	Path    string
	Query   url.Values // постоянные параметры
	Filters []Filter
	Sort    *Sort
	Paging  Paging
	// Items — путь к массиву записей в ответе ("data"); пусто — ответ сам массив.
	Items string
	// Total — путь к числу всех записей ("meta.total"); пусто — не считает.
	Total string
	// Fields — путь к значению поля в записи, если отличается ("state.id" для state_id).
	Fields map[string]string
}

// Source — сущности одного API.
type Source struct {
	client *upstream.Client
	mu     sync.RWMutex
	ends   map[string]*mapping
}

type mapping struct {
	entity *schema.Entity
	ep     Endpoint
	ops    map[string]map[expr.Op]*Filter
}

// New — источник над клиентом системы.
func New(c *upstream.Client) *Source { return &Source{client: c, ends: map[string]*mapping{}} }

// Map связывает сущность с эндпоинтом.
func (s *Source) Map(e *schema.Entity, ep Endpoint) *Source {
	m := &mapping{entity: e, ep: ep, ops: map[string]map[expr.Op]*Filter{}}
	for i := range ep.Filters {
		f := &ep.Filters[i]
		if m.ops[f.Field] == nil {
			m.ops[f.Field] = map[expr.Op]*Filter{}
		}
		m.ops[f.Field][f.Op] = f
	}
	s.mu.Lock()
	s.ends[e.Name] = m
	s.mu.Unlock()
	return s
}

func (s *Source) get(entity string) (*mapping, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.ends[entity]
	if !ok {
		return nil, fmt.Errorf("restsource: сущность %q не связана с эндпоинтом (Map)", entity)
	}
	return m, nil
}

// Capabilities реализует source.Source.
func (s *Source) Capabilities(entity string) source.Capabilities {
	m, err := s.get(entity)
	if err != nil {
		return source.Capabilities{}
	}
	caps := source.Capabilities{FieldOps: map[string]map[expr.Op]bool{}, MaxLimit: m.ep.Paging.MaxLimit,
		Offset: m.ep.Paging.Offset != "" || m.ep.Paging.Page != "", Total: m.ep.Total != "", MaxConcurrency: 4}
	for field, ops := range m.ops {
		caps.FieldOps[field] = map[expr.Op]bool{}
		for op := range ops {
			caps.FieldOps[field][op] = true
		}
	}
	if m.ep.Sort != nil {
		caps.Sort = true
		caps.SortFields = map[string]bool{}
		for _, f := range m.ep.Sort.Fields {
			caps.SortFields[f] = true
		}
	}
	return caps
}

// Fetch реализует source.Source.
func (s *Source) Fetch(ctx context.Context, c caller.Caller, r source.Request) (source.Page, error) {
	m, err := s.get(r.Entity)
	if err != nil {
		return source.Page{}, err
	}
	q := url.Values{}
	for k, vs := range m.ep.Query {
		q[k] = append([]string(nil), vs...)
	}
	for _, n := range expr.Conjuncts(r.Filter) {
		cmp, ok := n.(expr.Cmp)
		if !ok {
			return source.Page{}, fmt.Errorf("restsource: условие %T не поддержано", n)
		}
		f := m.ops[cmp.Field][cmp.Op]
		if f == nil {
			return source.Page{}, fmt.Errorf("restsource: %s %s не объявлен", cmp.Field, cmp.Op)
		}
		m.param(q, f, cmp.Value)
	}
	if len(r.Sort) > 0 && m.ep.Sort != nil {
		keys := r.Sort
		if !m.ep.Sort.Multi {
			keys = keys[:1]
		}
		parts := make([]string, len(keys))
		for i, k := range keys {
			name := k.Field
			if n, ok := m.ep.Sort.Names[name]; ok {
				name = n
			}
			if k.Desc {
				name = "-" + name
			}
			parts[i] = name
		}
		q.Set(m.ep.Sort.Param, strings.Join(parts, ","))
	}
	limit := r.Limit
	if limit == 0 {
		limit = 1 // только total
	}
	if mx := m.ep.Paging.MaxLimit; mx > 0 && limit > mx {
		limit = mx
	}
	p := m.ep.Paging
	switch {
	case p.Offset != "":
		q.Set(p.Offset, strconv.Itoa(r.Offset))
		if p.Limit != "" {
			q.Set(p.Limit, strconv.Itoa(limit))
		}
	case p.Page != "":
		if r.Offset%limit != 0 {
			return source.Page{}, fmt.Errorf("restsource: смещение %d не кратно странице %d", r.Offset, limit)
		}
		first := 1
		if p.ZeroBased {
			first = 0
		}
		q.Set(p.Page, strconv.Itoa(r.Offset/limit+first))
		if p.PerPage != "" {
			q.Set(p.PerPage, strconv.Itoa(limit))
		}
	}

	var body any
	if err := s.client.Get(ctx, c, m.ep.Path, q, &body); err != nil {
		return source.Page{}, err
	}
	items, _ := at(body, m.ep.Items).([]any)
	page := source.Page{}
	if m.ep.Total != "" {
		if n, ok := expr.Number(at(body, m.ep.Total)); ok {
			t := int64(n)
			page.Total = &t
			page.More = int64(r.Offset+len(items)) < t
		}
	} else {
		page.More = len(items) >= limit
	}
	if r.Limit == 0 {
		return page, nil
	}
	if len(items) > r.Limit {
		items = items[:r.Limit]
	}
	for _, it := range items {
		page.Records = append(page.Records, m.record(it, r.Fields))
	}
	return page, nil
}

func (m *mapping) param(q url.Values, f *Filter, v any) {
	field, _ := m.entity.Field(f.Field)
	format := f.Format
	if format == nil {
		format = func(v any) string { return formatValue(field, v) }
	}
	switch f.Op {
	case expr.In, expr.Nin, expr.Between:
		list, _ := v.([]any)
		vals := make([]string, len(list))
		for i, x := range list {
			vals[i] = format(x)
		}
		switch f.List {
		case Repeat:
			for _, x := range vals {
				q.Add(f.Param, x)
			}
		case Brackets:
			for _, x := range vals {
				q.Add(f.Param+"[]", x)
			}
		default:
			q.Set(f.Param, strings.Join(vals, ","))
		}
	default:
		q.Set(f.Param, format(v))
	}
}

func formatValue(f *schema.Field, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case time.Time:
		if f != nil && f.Type == schema.Date {
			return x.Format("2006-01-02")
		}
		return x.Format(time.RFC3339)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// record — запись API → запись движка по типам полей.
func (m *mapping) record(item any, fields []string) expr.Record {
	if len(fields) == 0 {
		for _, f := range m.entity.Fields {
			if f.Computed == nil {
				fields = append(fields, f.Name)
			}
		}
	}
	rec := make(expr.Record, len(fields))
	for _, name := range fields {
		f, ok := m.entity.Field(name)
		if !ok || f.Computed != nil {
			continue
		}
		path := name
		if p, ok := m.ep.Fields[name]; ok {
			path = p
		}
		rec[name] = convert(f.Type, at(item, path))
	}
	return rec
}

func convert(t schema.Type, v any) any {
	switch t {
	case schema.Integer:
		if n, ok := expr.Number(v); ok {
			return int64(n)
		}
		if s, ok := v.(string); ok {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
	case schema.Number:
		if n, ok := expr.Number(v); ok {
			return n
		}
		if s, ok := v.(string); ok {
			if n, err := strconv.ParseFloat(s, 64); err == nil {
				return n
			}
		}
	case schema.Date, schema.DateTime:
		if s, ok := v.(string); ok && s != "" {
			for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02", "02.01.2006"} {
				if tm, err := time.Parse(layout, s); err == nil {
					return tm
				}
			}
		}
	case schema.Bool:
		switch x := v.(type) {
		case float64:
			return x != 0
		case string:
			return x == "1" || x == "true"
		}
	}
	return v
}

// at — значение по пути через точку; пустой путь — само значение.
func at(v any, path string) any {
	if path == "" {
		return v
	}
	for part := range strings.SplitSeq(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[part]
	}
	return v
}
