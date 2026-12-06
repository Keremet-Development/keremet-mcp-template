// Package schema — описание данных, которые видит агент: сущности, поля, связи, справочники, права.
//
// Описание — единственный источник правды: из него движок строит схемы инструментов, проверяет
// запросы, применяет права на каждом уровне и пишет документацию. Руками схемы не пишутся.
package schema

import (
	"context"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// Type — тип поля.
type Type string

const (
	String   Type = "string"
	Integer  Type = "integer"
	Number   Type = "number"
	Date     Type = "date"
	DateTime Type = "datetime"
	Bool     Type = "boolean"
	Enum     Type = "enum"
)

// Operators — какие операторы фильтра у типа (query.md, раздел 3).
func (t Type) Operators() []expr.Op {
	switch t {
	case String:
		return []expr.Op{expr.Eq, expr.Ne, expr.In, expr.Nin, expr.Contains, expr.StartsWith, expr.Search, expr.IsNull}
	case Integer, Number, Date, DateTime:
		return []expr.Op{expr.Eq, expr.Ne, expr.In, expr.Nin, expr.Gt, expr.Gte, expr.Lt, expr.Lte, expr.Between, expr.IsNull}
	case Bool:
		return []expr.Op{expr.Eq, expr.IsNull}
	case Enum:
		return []expr.Op{expr.Eq, expr.Ne, expr.In, expr.Nin, expr.IsNull}
	}
	return nil
}

// Classification — гриф данных. Платформа понимает public < internal < dsp < secret.
type Classification string

const (
	Unclassified Classification = ""
	Public       Classification = "public"
	Internal     Classification = "internal"
	DSP          Classification = "dsp"
	Secret       Classification = "secret"
)

func (c Classification) rank() int {
	switch c {
	case Public:
		return 1
	case Internal:
		return 2
	case DSP:
		return 3
	case Secret:
		return 4
	}
	return 0
}

// MaxClassification — старший гриф.
func MaxClassification(a, b Classification) Classification {
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Visibility — что человек видит в поле.
type Visibility int

const (
	Visible Visibility = iota
	Masked
	Hidden
)

// AccessPolicy — видит ли человек сущность вообще (роль, право на маршрут).
type AccessPolicy interface {
	CanQuery(ctx context.Context, c caller.Caller, entity string) (bool, error)
}

// RowPolicy — какие строки сущности видит человек. Возвращает фильтр, который движок добавляет
// через И на каждом уровне. nil — все строки.
type RowPolicy interface {
	Scope(ctx context.Context, c caller.Caller, entity string) (expr.Node, error)
}

// FieldPolicy — видит ли человек поле.
type FieldPolicy interface {
	Visibility(ctx context.Context, c caller.Caller, entity, field string) (Visibility, error)
}

// Computed — вычисляемое поле: из каких полей и как.
type Computed struct {
	DependsOn []string
	Fn        func(r expr.Record) any
}

// Field — поле сущности.
type Field struct {
	Name        string
	Type        Type
	Description string

	Filterable bool
	Sortable   bool
	Groupable  bool
	// Searchable — оператор search (нечёткий поиск по ФИО, названию).
	Searchable bool

	// Dictionary — значения для Enum.
	Dictionary Dictionary
	// Computed — вычисляется после выборки; фильтр и сортировка по нему — в памяти.
	Computed *Computed

	// Visibility — nil: видно всем, кто видит сущность.
	Visibility FieldPolicy
	// Mask — как показывать маскированное значение. nil — "***".
	Mask func(v any) any
	// Classification — гриф поля.
	Classification Classification
	// Deprecated — чем заменить (имя поля): старое имя даёт подсказку, а не падение.
	Deprecated string
}

// Cardinality — сколько записей цели у связи.
type Cardinality string

const (
	One  Cardinality = "one"
	Many Cardinality = "many"
)

// Relation — связь. Запись цели связана, если цель[TargetKey] == эта[LocalKey].
//
//	у конкурса один госорган:      {Name: "state", Target: "state", One, LocalKey: "state_id", TargetKey: "id"}
//	у конкурса много кандидатов:   {Name: "candidates", Target: "candidate", Many, LocalKey: "id", TargetKey: "selection_id"}
type Relation struct {
	Name        string
	Target      string
	Cardinality Cardinality
	LocalKey    string
	TargetKey   string
	Description string
}

// Limits — лимиты запроса (query.md, раздел 8). Ноль — значение реестра.
type Limits struct {
	DefaultLimit       int
	MaxLimit           int
	MaxIDs             int
	MaxExpandDepth     int
	DefaultExpandLimit int
	MaxExpandLimit     int
	MaxRows            int
	MaxFilterNodes     int
	MaxInList          int
	MaxSourceCalls     int
	MaxInMemoryRows    int
	ResponseBudget     int
	MaxGroups          int
	Timeout            time.Duration
}

// DefaultLimits — лимиты по умолчанию.
var DefaultLimits = Limits{
	DefaultLimit:       20,
	MaxLimit:           100,
	MaxIDs:             100,
	MaxExpandDepth:     2,
	DefaultExpandLimit: 5,
	MaxExpandLimit:     20,
	MaxRows:            2000,
	MaxFilterNodes:     30,
	MaxInList:          100,
	MaxSourceCalls:     50,
	MaxInMemoryRows:    2000,
	ResponseBudget:     6000,
	MaxGroups:          100,
	Timeout:            10 * time.Second,
}

// Merge — лимиты сущности поверх лимитов реестра.
func (l Limits) Merge(over Limits) Limits {
	pick := func(a, b int) int {
		if b != 0 {
			return b
		}
		return a
	}
	out := Limits{
		DefaultLimit:       pick(l.DefaultLimit, over.DefaultLimit),
		MaxLimit:           pick(l.MaxLimit, over.MaxLimit),
		MaxIDs:             pick(l.MaxIDs, over.MaxIDs),
		MaxExpandDepth:     pick(l.MaxExpandDepth, over.MaxExpandDepth),
		DefaultExpandLimit: pick(l.DefaultExpandLimit, over.DefaultExpandLimit),
		MaxExpandLimit:     pick(l.MaxExpandLimit, over.MaxExpandLimit),
		MaxRows:            pick(l.MaxRows, over.MaxRows),
		MaxFilterNodes:     pick(l.MaxFilterNodes, over.MaxFilterNodes),
		MaxInList:          pick(l.MaxInList, over.MaxInList),
		MaxSourceCalls:     pick(l.MaxSourceCalls, over.MaxSourceCalls),
		MaxInMemoryRows:    pick(l.MaxInMemoryRows, over.MaxInMemoryRows),
		ResponseBudget:     pick(l.ResponseBudget, over.ResponseBudget),
		MaxGroups:          pick(l.MaxGroups, over.MaxGroups),
		Timeout:            l.Timeout,
	}
	if over.Timeout != 0 {
		out.Timeout = over.Timeout
	}
	return out
}

// Entity — сущность.
type Entity struct {
	// Name — имя в путях и ошибках: "selection".
	Name string
	// Tool — имя инструмента: "selections_query". Пусто — только вложенная (через expand).
	Tool string
	// Title — людям: «Ищет конкурсы».
	Title string
	// Description — модели: что это, синонимы, что видно. Остальное описание движок допишет сам.
	Description string
	// Examples — пример вопроса → аргументы (в описание инструмента).
	Examples []Example

	Key           string
	Fields        []Field
	Relations     []Relation
	DefaultFields []string
	// DefaultSort — "-deadline", "id".
	DefaultSort []string
	Limits      Limits

	Source source.Source
	// Access — nil: любой вошедший человек (или все, если Public).
	Access AccessPolicy
	// Rows — nil: все строки.
	Rows RowPolicy
	// Public — открытые данные: видны и без человека.
	Public bool
	// Classification — гриф всей сущности (минимальный для любого ответа).
	Classification Classification
}

// Example — пример для описания инструмента.
type Example struct {
	Question  string
	Arguments string
}

// Field — поле по имени.
func (e *Entity) Field(name string) (*Field, bool) {
	for i := range e.Fields {
		if e.Fields[i].Name == name {
			return &e.Fields[i], true
		}
	}
	return nil, false
}

// Relation — связь по имени.
func (e *Entity) Relation(name string) (*Relation, bool) {
	for i := range e.Relations {
		if e.Relations[i].Name == name {
			return &e.Relations[i], true
		}
	}
	return nil, false
}

// FieldNames — имена полей (для подсказок и enum схемы).
func (e *Entity) FieldNames() []string {
	out := make([]string, 0, len(e.Fields))
	for _, f := range e.Fields {
		if f.Deprecated == "" {
			out = append(out, f.Name)
		}
	}
	return out
}
