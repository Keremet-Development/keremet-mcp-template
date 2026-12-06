// Package source — откуда движок берёт данные: SQL, REST API системы, память (тесты).
//
// Источник честно объявляет, что умеет сам (Capabilities). Всё остальное движок делает в памяти
// (с лимитом строк) или отказывает. Набор тестов sourcetest проверяет, что источник выполняет
// объявленное полностью — так любой источник подставляется вместо другого (принцип подстановки).
package source

import (
	"context"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
)

// SortKey — поле и направление.
type SortKey struct {
	Field string
	Desc  bool
}

// Request — выборка записей одной сущности.
type Request struct {
	Entity string
	// Filter — только то, что источник умеет (движок проверил по Capabilities). Rel — только при
	// RelationFilters и только к сущностям этого же источника.
	Filter expr.Node
	// Fields — какие поля нужны (ключ и поля для связей движок добавляет сам). Пусто — все.
	Fields []string
	// Sort — порядок; последний ключ всегда — ключ сущности (порядок стабилен).
	Sort []SortKey
	// Limit — сколько записей. 0 — без записей (только Total).
	Limit int
	// After — значения ключей сортировки последней записи прошлой страницы (keyset). Только при Keyset.
	After []any
	// Offset — смещение. Только при Offset.
	Offset int
	// WithTotal — посчитать всего подходящих (без Limit). Только при Total.
	WithTotal bool
}

// Page — ответ источника.
type Page struct {
	Records []expr.Record
	// Total — всего подходящих; nil — не считали.
	Total *int64
	// More — есть ли записи после этой страницы (если Total неизвестен).
	More bool
}

// Capabilities — что источник делает сам.
type Capabilities struct {
	// Operators — какие операторы источник понимает. nil — никакие (фильтр целиком в памяти).
	Operators map[expr.Op]bool
	// FilterFields — по каким полям источник фильтрует. nil — по любым.
	FilterFields map[string]bool
	// FieldOps — точнее: какие операторы по какому полю (у REST фильтры поштучные). Задано — Operators и
	// FilterFields не смотрятся.
	FieldOps map[string]map[expr.Op]bool
	// Logic — понимает ли Or и Not (иначе — только И верхнего уровня).
	Logic bool
	// RelationFilters — фильтры через связи (Rel) к сущностям этого же источника.
	RelationFilters bool
	// Sort — сортирует ли сам. SortFields — по каким полям (nil — по любым).
	Sort       bool
	SortFields map[string]bool
	// Keyset — страницы по After; Offset — по смещению. Ни того ни другого — только первая страница.
	Keyset bool
	Offset bool
	// Total — считает ли всего подходящих.
	Total bool
	// MaxLimit — больше записей за раз не отдаёт (0 — без ограничения).
	MaxLimit int
	// MaxInList — длина списка для In (0 — без ограничения).
	MaxInList int
	// MaxConcurrency — сколько запросов к источнику можно слать параллельно.
	MaxConcurrency int
}

// SupportsOp — понимает ли источник оператор по полю.
func (c Capabilities) SupportsOp(field string, op expr.Op) bool {
	if c.FieldOps != nil {
		return c.FieldOps[field][op]
	}
	if c.FilterFields != nil && !c.FilterFields[field] {
		return false
	}
	return c.Operators[op]
}

// SupportsSort — сортирует ли источник по полям.
func (c Capabilities) SupportsSort(keys []SortKey) bool {
	if !c.Sort {
		return len(keys) == 0
	}
	if c.SortFields == nil {
		return true
	}
	for _, k := range keys {
		if !c.SortFields[k.Field] {
			return false
		}
	}
	return true
}

// AllOperators — все операторы (для SQL и памяти).
func AllOperators() map[expr.Op]bool {
	m := map[expr.Op]bool{}
	for _, op := range []expr.Op{expr.Eq, expr.Ne, expr.In, expr.Nin, expr.Gt, expr.Gte, expr.Lt, expr.Lte,
		expr.Between, expr.Contains, expr.StartsWith, expr.Search, expr.IsNull} {
		m[op] = true
	}
	return m
}

// Source — источник записей.
type Source interface {
	Capabilities(entity string) Capabilities
	Fetch(ctx context.Context, c caller.Caller, r Request) (Page, error)
}

// Bucket — шаг группировки дат.
type Bucket string

const (
	Day     Bucket = "day"
	Week    Bucket = "week"
	Month   Bucket = "month"
	Quarter Bucket = "quarter"
	Year    Bucket = "year"
)

// GroupKey — поле группировки (с шагом для дат).
type GroupKey struct {
	Field  string
	Bucket Bucket
	// Alias — имя ключа в ответе.
	Alias string
}

// Metric — метрика.
type Metric struct {
	// Func — count, count_distinct, sum, avg, min, max.
	Func  string
	Field string
	// Alias — имя в ответе: count, sum_<поле>…
	Alias string
}

// AggregateRequest — подсчёт.
type AggregateRequest struct {
	Entity  string
	Filter  expr.Node
	GroupBy []GroupKey
	Metrics []Metric
	// Sort — по алиасам ключей и метрик.
	Sort  []SortKey
	Limit int
}

// Group — одна группа: значения ключей и метрик по алиасам.
type Group map[string]any

// Aggregator — источник, который считает сам (SQL GROUP BY).
type Aggregator interface {
	CanAggregate(entity string, r AggregateRequest) bool
	Aggregate(ctx context.Context, c caller.Caller, r AggregateRequest) (groups []Group, totalGroups int64, err error)
}
