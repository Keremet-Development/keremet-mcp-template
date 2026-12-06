// Package sqlsource — источник поверх SQL базы (database/sql): Postgres, MySQL или свой Dialect.
//
// Умеет всё, что объявляет движку: операторы, логику, фильтры через связи (EXISTS к таблицам этой же
// базы), сортировку, keyset и offset, total, подсчёты (GROUP BY). Подключение:
//
//	db, _ := sql.Open("pgx", dsn)
//	src := sqlsource.New(db, sqlsource.Postgres)
//	sel := &schema.Entity{Name: "selection", Source: src, ...}
//	src.Map(sel, "public.selections", sqlsource.Columns{"state_id": "org_id"})
//
// Права строк (RowPolicy) движок добавляет в фильтр сам, источнику ничего делать не нужно.
package sqlsource

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// Querier — *sql.DB, *sql.Conn или *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Columns — поле сущности → столбец, где имена различаются.
type Columns map[string]string

// Source — таблицы одной базы.
type Source struct {
	db      Querier
	dialect Dialect
	mu      sync.RWMutex
	tables  map[string]*table
	// MaxInList — длина списка IN (параметров у запроса не бесконечно). 0 — 1000.
	MaxInList int
	// MaxConcurrency — сколько запросов движок может слать параллельно. 0 — 4.
	MaxConcurrency int
}

type table struct {
	entity *schema.Entity
	name   string
	cols   Columns
}

func (t *table) column(field string) (string, bool) {
	f, ok := t.entity.Field(field)
	if !ok || f.Computed != nil {
		return "", false
	}
	if c, ok := t.cols[field]; ok {
		return c, true
	}
	return field, true
}

// New — источник над базой.
func New(db Querier, d Dialect) *Source {
	return &Source{db: db, dialect: d, tables: map[string]*table{}}
}

// Map связывает сущность с таблицей. Типы полей берутся из сущности (для чтения значений).
func (s *Source) Map(e *schema.Entity, tableName string, cols Columns) *Source {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tables[e.Name] = &table{entity: e, name: tableName, cols: cols}
	return s
}

func (s *Source) table(entity string) (*table, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tables[entity]
	if !ok {
		return nil, fmt.Errorf("sqlsource: сущность %q не связана с таблицей (Map)", entity)
	}
	return t, nil
}

// Capabilities реализует source.Source.
func (s *Source) Capabilities(string) source.Capabilities {
	return source.Capabilities{
		Operators:       source.AllOperators(),
		Logic:           true,
		RelationFilters: true,
		Sort:            true,
		Keyset:          true,
		Offset:          true,
		Total:           true,
		MaxInList:       cmp(s.MaxInList, 1000),
		MaxConcurrency:  cmp(s.MaxConcurrency, 4),
	}
}

func cmp(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func (s *Source) newBuilder() *builder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &builder{s: &Source{dialect: s.dialect, tables: s.tables}}
}

// Fetch реализует source.Source.
func (s *Source) Fetch(ctx context.Context, _ caller.Caller, r source.Request) (source.Page, error) {
	t, err := s.table(r.Entity)
	if err != nil {
		return source.Page{}, err
	}
	var page source.Page
	if r.WithTotal {
		b := s.newBuilder()
		a := b.nextAlias()
		where, err := b.where(t, a, r.Filter)
		if err != nil {
			return page, err
		}
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s %s WHERE %s", s.dialect.Quote(t.name), a, where)
		var n int64
		if err := s.queryRow(ctx, q, b.args, &n); err != nil {
			return page, err
		}
		page.Total = &n
	}
	if r.Limit == 0 {
		return page, nil
	}

	b := s.newBuilder()
	a := b.nextAlias()
	fields := r.Fields
	if len(fields) == 0 {
		for _, f := range t.entity.Fields {
			if f.Computed == nil {
				fields = append(fields, f.Name)
			}
		}
	}
	sel := make([]string, 0, len(fields))
	var outFields []string
	for _, f := range fields {
		c, err := b.col(t, a, f)
		if err != nil {
			continue // вычисляемое или чужое поле: его посчитает движок
		}
		sel = append(sel, c+" AS "+s.dialect.Quote(f))
		outFields = append(outFields, f)
	}
	where, err := b.where(t, a, r.Filter)
	if err != nil {
		return page, err
	}
	sortCols := make([]string, len(r.Sort))
	for i, k := range r.Sort {
		if sortCols[i], err = b.col(t, a, k.Field); err != nil {
			return page, err
		}
	}
	if r.After != nil {
		where += " AND " + b.after(sortCols, r.Sort, r.After)
	}
	q := fmt.Sprintf("SELECT %s FROM %s %s WHERE %s", strings.Join(sel, ", "), s.dialect.Quote(t.name), a, where)
	if len(r.Sort) > 0 {
		q += " ORDER BY " + b.orderBy(sortCols, r.Sort)
	}
	if r.Limit > 0 {
		q += " LIMIT " + strconv.Itoa(r.Limit+1) // +1 — узнать, есть ли ещё
	}
	if r.Offset > 0 {
		q += " OFFSET " + strconv.Itoa(r.Offset)
	}
	recs, err := s.query(ctx, q, b.args, func(name string) (schema.Type, bool) {
		f, ok := t.entity.Field(name)
		if !ok {
			return "", false
		}
		return f.Type, true
	})
	if err != nil {
		return page, err
	}
	if r.Limit > 0 && len(recs) > r.Limit {
		recs, page.More = recs[:r.Limit], true
	}
	page.Records = recs
	return page, nil
}

// CanAggregate реализует source.Aggregator: все поля — столбцы этой таблицы, связи — в этой базе.
func (s *Source) CanAggregate(entity string, r source.AggregateRequest) bool {
	t, err := s.table(entity)
	if err != nil {
		return false
	}
	for _, g := range r.GroupBy {
		if _, ok := t.column(g.Field); !ok {
			return false
		}
	}
	for _, m := range r.Metrics {
		if _, ok := t.column(m.Field); m.Field != "" && !ok {
			return false
		}
	}
	b := s.newBuilder()
	_, err = b.where(t, b.nextAlias(), r.Filter)
	return err == nil
}

// Aggregate реализует source.Aggregator. Ключи с шагом дат — time.Time начала периода.
func (s *Source) Aggregate(ctx context.Context, _ caller.Caller, r source.AggregateRequest) ([]source.Group, int64, error) {
	t, err := s.table(r.Entity)
	if err != nil {
		return nil, 0, err
	}
	b := s.newBuilder()
	a := b.nextAlias()
	exprs := map[string]string{}
	types := map[string]schema.Type{}
	var sel, group []string
	for _, g := range r.GroupBy {
		c, err := b.col(t, a, g.Field)
		if err != nil {
			return nil, 0, err
		}
		f, _ := t.entity.Field(g.Field)
		types[g.Alias] = f.Type
		if g.Bucket != "" {
			c = s.dialect.DateTrunc(g.Bucket, c)
			types[g.Alias] = schema.Date
		}
		exprs[g.Alias] = c
		sel = append(sel, c+" AS "+s.dialect.Quote(g.Alias))
		group = append(group, c)
	}
	for _, m := range r.Metrics {
		var c string
		if m.Field != "" {
			if c, err = b.col(t, a, m.Field); err != nil {
				return nil, 0, err
			}
			if f, _ := t.entity.Field(m.Field); m.Func == "min" || m.Func == "max" {
				types[m.Alias] = f.Type
			}
		}
		var e string
		switch m.Func {
		case "count":
			e = "COUNT(*)"
		case "count_distinct":
			e = "COUNT(DISTINCT " + c + ")"
		case "sum", "avg", "min", "max":
			e = strings.ToUpper(m.Func) + "(" + c + ")"
		default:
			return nil, 0, fmt.Errorf("sqlsource: метрика %q не поддержана", m.Func)
		}
		if m.Func == "sum" || m.Func == "avg" {
			types[m.Alias] = schema.Number
		}
		exprs[m.Alias] = e
		sel = append(sel, e+" AS "+s.dialect.Quote(m.Alias))
	}
	where, err := b.where(t, a, r.Filter)
	if err != nil {
		return nil, 0, err
	}
	from := fmt.Sprintf(" FROM %s %s WHERE %s", s.dialect.Quote(t.name), a, where)
	groupBy := ""
	if len(group) > 0 {
		groupBy = " GROUP BY " + strings.Join(group, ", ")
	}
	var total int64 = 1
	if len(group) > 0 {
		q := "SELECT COUNT(*) FROM (SELECT 1 AS one" + from + groupBy + ") g"
		if err := s.queryRow(ctx, q, b.args, &total); err != nil {
			return nil, 0, err
		}
	}
	// сортировка снаружи по псевдонимам: в Postgres псевдоним нельзя использовать внутри выражения,
	// а MySQL с ONLY_FULL_GROUP_BY не принимает (выражение IS NULL) в ORDER BY группировки
	var keys []source.SortKey
	var cols []string
	seen := map[string]bool{}
	for _, k := range r.Sort {
		if _, ok := exprs[k.Field]; ok && !seen[k.Field] {
			seen[k.Field] = true
			keys, cols = append(keys, k), append(cols, "g."+s.dialect.Quote(k.Field))
		}
	}
	for _, g := range r.GroupBy {
		if !seen[g.Alias] {
			keys, cols = append(keys, source.SortKey{Field: g.Alias}), append(cols, "g."+s.dialect.Quote(g.Alias))
		}
	}
	q := "SELECT * FROM (SELECT " + strings.Join(sel, ", ") + from + groupBy + ") g"
	if len(keys) > 0 {
		q += " ORDER BY " + b.orderBy(cols, keys)
	}
	if r.Limit > 0 {
		q += " LIMIT " + strconv.Itoa(r.Limit)
	}
	recs, err := s.query(ctx, q, b.args, func(name string) (schema.Type, bool) {
		ty, ok := types[name]
		return ty, ok
	})
	if err != nil {
		return nil, 0, err
	}
	groups := make([]source.Group, len(recs))
	for i, rec := range recs {
		for _, m := range r.Metrics {
			if m.Func == "count" || m.Func == "count_distinct" {
				if n, ok := expr.Number(rec[m.Alias]); ok {
					rec[m.Alias] = int64(n)
				}
			}
		}
		groups[i] = source.Group(rec)
	}
	return groups, total, nil
}

func (s *Source) queryRow(ctx context.Context, q string, args []any, dst *int64) error {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("sqlsource: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return fmt.Errorf("sqlsource: пустой ответ на COUNT")
	}
	var v any
	if err := rows.Scan(&v); err != nil {
		return err
	}
	n, ok := expr.Number(normalize(v, schema.Integer, true))
	if !ok {
		return fmt.Errorf("sqlsource: COUNT вернул %T", v)
	}
	*dst = int64(n)
	return rows.Err()
}

// query читает строки; typeOf — тип поля по имени столбца (для приведения значений).
func (s *Source) query(ctx context.Context, q string, args []any, typeOf func(string) (schema.Type, bool)) ([]expr.Record, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlsource: %w", err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []expr.Record
	vals := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rec := make(expr.Record, len(names))
		for i, n := range names {
			ty, known := typeOf(n)
			rec[n] = normalize(vals[i], ty, known)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// normalize приводит значение драйвера к типам движка: int64, float64, string, bool, time.Time.
func normalize(v any, t schema.Type, known bool) any {
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	if !known {
		return v
	}
	switch t {
	case schema.Integer:
		switch x := v.(type) {
		case string:
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				return n
			}
		case float64:
			return int64(x)
		case int32:
			return int64(x)
		}
	case schema.Number:
		switch x := v.(type) {
		case string:
			if f, err := strconv.ParseFloat(x, 64); err == nil {
				return f
			}
		case int64:
			return float64(x)
		case int32:
			return float64(x)
		case float32:
			return float64(x)
		}
	case schema.Bool:
		switch x := v.(type) {
		case int64:
			return x != 0
		case string:
			return x == "1" || x == "t" || x == "true"
		}
	case schema.Date, schema.DateTime:
		if x, ok := v.(string); ok {
			for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02"} {
				if tm, err := time.ParseInLocation(layout, x, time.UTC); err == nil {
					return tm
				}
			}
		}
	}
	return v
}
