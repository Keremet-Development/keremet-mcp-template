// Package expr — дерево фильтра, записи и сравнение значений. Самый нижний слой: его знают и движок
// запросов, и источники данных, и права (область видимости строк — тоже фильтр).
//
// Значения в дереве уже приведены к типам полей: строки, int64, float64, bool, time.Time.
// Названия справочников заменены кодами. Пути через связи заменены узлами Rel.
package expr

import (
	"fmt"
	"strings"
	"time"
)

// Op — оператор сравнения.
type Op string

const (
	Eq         Op = "eq"
	Ne         Op = "ne"
	In         Op = "in"
	Nin        Op = "nin"
	Gt         Op = "gt"
	Gte        Op = "gte"
	Lt         Op = "lt"
	Lte        Op = "lte"
	Between    Op = "between"
	Contains   Op = "contains"
	StartsWith Op = "starts_with"
	Search     Op = "search"
	IsNull     Op = "is_null"
)

// Record — запись: поле → значение. Поля связей «один» — вложенные Record, «много» — []Record.
type Record map[string]any

// Node — узел фильтра.
type Node interface{ isNode() }

// And — все условия.
type And []Node

// Or — хотя бы одно.
type Or []Node

// Not — отрицание.
type Not struct{ Node Node }

// Cmp — сравнение поля сущности со значением. Для In/Nin Value — []any, для Between — [2]any,
// для IsNull — bool.
type Cmp struct {
	Field string
	Op    Op
	Value any
}

// Quant — как связь «много» участвует в фильтре.
type Quant string

const (
	Any   Quant = "any"   // есть хотя бы одна подходящая
	None  Quant = "none"  // нет ни одной подходящей
	Count Quant = "count" // число подходящих сравнивается с CountOp/CountValue
)

// Rel — фильтр через связь. Связь «один» (путь state.name) — Rel с Quant=Any.
//
// LocalKey — поле текущей сущности, TargetKey — поле цели: запись цели связана, если
// цель[TargetKey] == текущая[LocalKey]. Filter — условие на цель, уже вместе с областью видимости
// строк цели. Target и TargetSource движок заполняет для источников, которые сами умеют соединения.
type Rel struct {
	Relation   string
	Target     string
	LocalKey   string
	TargetKey  string
	Quant      Quant
	Filter     Node
	CountOp    Op
	CountValue int64
	// TargetSource — источник цели (any, чтобы не тянуть пакет source сюда).
	TargetSource any
}

// Const — условие-константа: Const(false) — «ни одной строки» (нет прав), Const(true) — «все».
type Const bool

func (Const) isNode() {}
func (And) isNode()   {}
func (Or) isNode()    {}
func (Not) isNode()   {}
func (Cmp) isNode()   {}
func (Rel) isNode()   {}

// Conj собирает И из непустых узлов. Нет узлов — nil (без условия).
func Conj(nodes ...Node) Node {
	var out And
	for _, n := range nodes {
		switch v := n.(type) {
		case nil:
		case And:
			out = append(out, v...)
		default:
			out = append(out, v)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return out
}

// Conjuncts — верхние условия И (для разделения «источник сам / в памяти»).
func Conjuncts(n Node) []Node {
	switch v := n.(type) {
	case nil:
		return nil
	case And:
		var out []Node
		for _, c := range v {
			out = append(out, Conjuncts(c)...)
		}
		return out
	}
	return []Node{n}
}

// Walk обходит дерево (вложенные фильтры связей — тоже).
func Walk(n Node, fn func(Node) bool) {
	if n == nil || !fn(n) {
		return
	}
	switch v := n.(type) {
	case And:
		for _, c := range v {
			Walk(c, fn)
		}
	case Or:
		for _, c := range v {
			Walk(c, fn)
		}
	case Not:
		Walk(v.Node, fn)
	case Rel:
		Walk(v.Filter, fn)
	}
}

// Fields — поля сущности, упомянутые в фильтре (без полей внутри связей).
func Fields(n Node) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(Node)
	walk = func(n Node) {
		switch v := n.(type) {
		case And:
			for _, c := range v {
				walk(c)
			}
		case Or:
			for _, c := range v {
				walk(c)
			}
		case Not:
			walk(v.Node)
		case Cmp:
			if !seen[v.Field] {
				seen[v.Field] = true
				out = append(out, v.Field)
			}
		case Rel:
			if !seen[v.LocalKey] {
				seen[v.LocalKey] = true
				out = append(out, v.LocalKey)
			}
		}
	}
	walk(n)
	return out
}

// Match — подходит ли запись под фильтр. Узлы Rel в памяти не вычисляются: движок заменяет их
// списками ключей до вызова. Встретился Rel — ошибка.
func Match(n Node, r Record) (bool, error) {
	switch v := n.(type) {
	case nil:
		return true, nil
	case And:
		for _, c := range v {
			ok, err := Match(c, r)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	case Or:
		for _, c := range v {
			ok, err := Match(c, r)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	case Not:
		ok, err := Match(v.Node, r)
		return !ok, err
	case Cmp:
		return matchCmp(v, r[v.Field])
	case Const:
		return bool(v), nil
	case Rel:
		return false, fmt.Errorf("expr: фильтр через связь %q не вычисляется в памяти", v.Relation)
	}
	return false, fmt.Errorf("expr: неизвестный узел %T", n)
}

func matchCmp(c Cmp, have any) (bool, error) {
	if c.Op == IsNull {
		want, _ := c.Value.(bool)
		return (have == nil) == want, nil
	}
	if have == nil {
		// SQL-семантика: с NULL ничего не сравнивается, кроме ne/nin (их «не равно» — истина).
		return c.Op == Ne || c.Op == Nin, nil
	}
	switch c.Op {
	case Eq:
		return Equal(have, c.Value), nil
	case Ne:
		return !Equal(have, c.Value), nil
	case In, Nin:
		list, _ := c.Value.([]any)
		found := false
		for _, v := range list {
			if Equal(have, v) {
				found = true
				break
			}
		}
		return found == (c.Op == In), nil
	case Gt, Gte, Lt, Lte:
		cmp, ok := Compare(have, c.Value)
		if !ok {
			return false, nil
		}
		switch c.Op {
		case Gt:
			return cmp > 0, nil
		case Gte:
			return cmp >= 0, nil
		case Lt:
			return cmp < 0, nil
		}
		return cmp <= 0, nil
	case Between:
		pair, _ := c.Value.([]any)
		if len(pair) != 2 {
			return false, fmt.Errorf("expr: between ждёт два значения")
		}
		lo, ok1 := Compare(have, pair[0])
		hi, ok2 := Compare(have, pair[1])
		return ok1 && ok2 && lo >= 0 && hi <= 0, nil
	case Contains, StartsWith, Search:
		s, ok := have.(string)
		want, ok2 := c.Value.(string)
		if !ok || !ok2 {
			return false, nil
		}
		s, want = Fold(s), Fold(want)
		switch c.Op {
		case Contains:
			return strings.Contains(s, want), nil
		case StartsWith:
			return strings.HasPrefix(s, want), nil
		}
		return SearchMatch(s, want), nil
	}
	return false, fmt.Errorf("expr: неизвестный оператор %q", c.Op)
}

// Fold — строка для сравнения без регистра и лишних пробелов, ё = е.
func Fold(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "ё", "е")
	return strings.Join(strings.Fields(s), " ")
}

// SearchMatch — нечёткий поиск в памяти: каждое слово запроса — начало какого-то слова строки.
func SearchMatch(haystack, query string) bool {
	words := strings.Fields(Fold(haystack))
	for q := range strings.FieldsSeq(Fold(query)) {
		found := false
		for _, w := range words {
			if strings.HasPrefix(w, q) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Equal — равенство с учётом чисел разных типов и времени.
func Equal(a, b any) bool {
	if c, ok := Compare(a, b); ok {
		return c == 0
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// Compare — порядок двух значений: -1, 0, 1. ok=false — несравнимы (разные типы).
func Compare(a, b any) (int, bool) {
	if af, ok := Number(a); ok {
		if bf, ok := Number(b); ok {
			return sign(af - bf), true
		}
		return 0, false
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(av, bv), true
	case time.Time:
		bv, ok := b.(time.Time)
		if !ok {
			return 0, false
		}
		return av.Compare(bv), true
	case bool:
		bv, ok := b.(bool)
		if !ok {
			return 0, false
		}
		switch {
		case av == bv:
			return 0, true
		case !av:
			return -1, true
		}
		return 1, true
	}
	return 0, false
}

// Number — значение как float64, если это число.
func Number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func sign(f float64) int {
	switch {
	case f < 0:
		return -1
	case f > 0:
		return 1
	}
	return 0
}

// Simplify сворачивает константы: И с ложью — ложь, ИЛИ с истиной — истина, истина в И выпадает.
// Результат nil — без условия. Источникам константы не нужны: движок отвечает пустым списком сам.
func Simplify(n Node) Node {
	switch v := n.(type) {
	case And:
		var out And
		for _, c := range v {
			c = Simplify(c)
			switch cv := c.(type) {
			case nil:
			case Const:
				if !cv {
					return Const(false)
				}
			case And:
				out = append(out, cv...)
			default:
				out = append(out, c)
			}
		}
		return Conj(out...)
	case Or:
		var out Or
		for _, c := range v {
			c = Simplify(c)
			switch cv := c.(type) {
			case nil:
				return nil // ИЛИ с «без условия» — без условия
			case Const:
				if cv {
					return nil
				}
			default:
				out = append(out, c)
			}
		}
		switch len(out) {
		case 0:
			return Const(false)
		case 1:
			return out[0]
		}
		return out
	case Not:
		inner := Simplify(v.Node)
		switch iv := inner.(type) {
		case nil:
			return Const(false)
		case Const:
			if iv {
				return Const(false)
			}
			return nil
		}
		return Not{inner}
	case Const:
		if v {
			return nil
		}
		return v
	case Rel:
		v.Filter = Simplify(v.Filter)
		return v
	}
	return n
}

// IsFalse — условие заведомо ложно.
func IsFalse(n Node) bool {
	c, ok := n.(Const)
	return ok && !bool(c)
}
