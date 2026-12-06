package query

import (
	"fmt"
	"slices"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

// maxEnumValues — справочник длиннее не кладётся в enum схемы: сервер ищет по названию сам.
const maxEnumValues = 50

// pathDepth — глубина путей через связи «один» в fields и filter.
const pathDepth = 2

// Tool — описание инструмента *_query для регистрации в MCP.
type Tool struct {
	Name         string
	Entity       string
	Title        string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
}

// Tools — инструменты всех корневых сущностей (с Tool) в порядке добавления.
func (e *Engine) Tools() []Tool {
	var out []Tool
	for _, ent := range e.Registry.Entities() {
		if ent.Tool == "" {
			continue
		}
		g := &schemaGen{reg: e.Registry, defs: map[string]any{}}
		in := g.input(ent)
		out = append(out, Tool{
			Name:         ent.Tool,
			Entity:       ent.Name,
			Title:        ent.Title,
			Description:  g.description(ent, e.zone()),
			InputSchema:  in,
			OutputSchema: g.output(ent),
		})
	}
	return out
}

type schemaGen struct {
	reg  *schema.Registry
	defs map[string]any
}

func obj(props map[string]any, extra ...any) map[string]any {
	m := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i].(string)] = extra[i+1]
	}
	return m
}

func ref(name string) map[string]any { return map[string]any{"$ref": "#/$defs/" + name} }

func (g *schemaGen) input(e *schema.Entity) map[string]any {
	lim := g.reg.LimitsOf(e)
	key, _ := e.Field(e.Key)
	props := map[string]any{
		"ids": map[string]any{"type": "array", "items": g.scalar(key), "maxItems": lim.MaxIDs,
			"description": "Выборка по ключам пакетом (вместо вызова на каждую запись)."},
		"fields": g.fieldsRef(e),
		"filter": g.filterRef(e),
		"expand": g.expandRef(e, lim.MaxExpandDepth),
		"sort":   g.sortSchema(e),
		"limit": map[string]any{"type": "integer", "minimum": 0, "maximum": lim.MaxLimit, "default": lim.DefaultLimit,
			"description": "Сколько записей верхнего уровня."},
		"cursor": map[string]any{"type": "string",
			"description": "next_cursor прошлого ответа; остальные параметры — те же."},
		"aggregate": g.aggregateSchema(e, lim),
	}
	s := obj(props)
	s["$defs"] = g.defs
	return s
}

// --- поля ---

func (g *schemaGen) fieldsRef(e *schema.Entity) map[string]any {
	name := "fields_" + e.Name
	if _, ok := g.defs[name]; !ok {
		g.defs[name] = map[string]any{"type": "array", "uniqueItems": true,
			"items":       map[string]any{"type": "string", "enum": g.reg.Paths(e, pathDepth)},
			"description": fmt.Sprintf("Поля; через связи «один» — путём через точку. Нет — %s.", strings.Join(defaultFields(e), ", "))}
	}
	return ref(name)
}

func defaultFields(e *schema.Entity) []string {
	if len(e.DefaultFields) > 0 {
		return e.DefaultFields
	}
	var out []string
	for _, f := range e.Fields {
		if f.Deprecated == "" && f.Visibility == nil {
			out = append(out, f.Name)
		}
	}
	return out
}

func (g *schemaGen) sortSchema(e *schema.Entity) map[string]any {
	var keys []string
	for _, f := range e.Fields {
		if f.Sortable && f.Deprecated == "" {
			keys = append(keys, f.Name, "-"+f.Name)
		}
	}
	return map[string]any{"type": "array", "uniqueItems": true, "items": map[string]any{"type": "string", "enum": keys},
		"description": "Порядок; «-» — по убыванию. Ключ добавляется последним сам."}
}

// --- значения ---

func fieldJSONType(t schema.Type) string {
	switch t {
	case schema.Integer:
		return "integer"
	case schema.Number:
		return "number"
	case schema.Bool:
		return "boolean"
	}
	return "string"
}

// scalar — значение поля во входе (фильтр, ids).
func (g *schemaGen) scalar(f *schema.Field) map[string]any {
	s := map[string]any{"type": fieldJSONType(f.Type)}
	switch f.Type {
	case schema.Date, schema.DateTime:
		s["description"] = "ISO 8601 или now, today, ±N(d|w|m|y), start_of_week|month|quarter|year"
	case schema.Enum:
		if labels := staticLabels(f, g.reg.Language); labels != nil {
			s["enum"] = labels
		} else {
			s["description"] = "название или код из справочника"
		}
	}
	return s
}

func staticLabels(f *schema.Field, lang string) []string {
	st, ok := f.Dictionary.(schema.Static)
	if !ok || len(st) > maxEnumValues {
		return nil
	}
	out := make([]string, len(st))
	for i, v := range st {
		out[i] = v.Label(lang)
	}
	return out
}

// output — значение поля в ответе.
func (g *schemaGen) outScalar(f *schema.Field) map[string]any {
	s := g.scalar(f)
	delete(s, "description")
	switch f.Type {
	case schema.Date:
		s["format"] = "date"
	case schema.DateTime:
		s["format"] = "date-time"
	}
	if f.Description != "" {
		s["description"] = f.Description
	}
	s["type"] = []string{s["type"].(string), "null"}
	if f.Visibility != nil && f.Mask != nil {
		// маскированное значение — строка
		s["type"] = []string{s["type"].([]string)[0], "string", "null"}
		delete(s, "enum")
	}
	return s
}

// --- фильтр ---

func opsSchema(f *schema.Field, val map[string]any) map[string]any {
	props := map[string]any{}
	list := map[string]any{"type": "array", "items": val}
	for _, op := range f.Type.Operators() {
		switch op {
		case expr.In, expr.Nin:
			props[string(op)] = list
		case expr.Between:
			props[string(op)] = map[string]any{"type": "array", "items": val, "minItems": 2, "maxItems": 2}
		case expr.IsNull:
			props[string(op)] = map[string]any{"type": "boolean"}
		case expr.Search:
			if f.Searchable {
				props[string(op)] = map[string]any{"type": "string", "description": "нечёткий поиск"}
			}
		default:
			props[string(op)] = val
		}
	}
	return obj(props, "minProperties", 1)
}

func (g *schemaGen) filterRef(e *schema.Entity) map[string]any {
	name := "filter_" + e.Name
	if _, ok := g.defs[name]; ok {
		return ref(name)
	}
	g.defs[name] = nil // занять имя до рекурсии
	props := map[string]any{
		"and": map[string]any{"type": "array", "items": ref(name)},
		"or":  map[string]any{"type": "array", "items": ref(name)},
		"not": ref(name),
	}
	for _, path := range g.reg.Paths(e, pathDepth) {
		p, err := g.reg.ResolvePath(e, path)
		if err != nil || !p.Field.Filterable {
			continue
		}
		val := g.scalar(p.Field)
		props[path] = map[string]any{"anyOf": []any{val, opsSchema(p.Field, val)}}
	}
	for _, rel := range e.Relations {
		t, ok := g.reg.Entity(rel.Target)
		if !ok {
			continue
		}
		q := map[string]any{"any": g.filterRef(t), "none": g.filterRef(t)}
		if rel.Cardinality == schema.Many {
			cnt := map[string]any{"type": "integer", "minimum": 0}
			q["count"] = map[string]any{"anyOf": []any{cnt, obj(map[string]any{
				"eq": cnt, "ne": cnt, "gt": cnt, "gte": cnt, "lt": cnt, "lte": cnt}, "minProperties", 1)}}
		}
		props[rel.Name] = obj(q, "minProperties", 1, "maxProperties", 1)
	}
	g.defs[name] = obj(props, "description", "Условие: ключи — И; значение — равенство или объект операторов.")
	return ref(name)
}

// --- expand ---

func (g *schemaGen) expandRef(e *schema.Entity, depth int) map[string]any {
	name := fmt.Sprintf("expand_%s_%d", e.Name, depth)
	if _, ok := g.defs[name]; ok {
		return ref(name)
	}
	g.defs[name] = nil
	lim := g.reg.LimitsOf(e)
	props := map[string]any{}
	for _, rel := range e.Relations {
		t, ok := g.reg.Entity(rel.Target)
		if !ok {
			continue
		}
		spec := map[string]any{"fields": g.fieldsRef(t)}
		if depth > 1 {
			spec["expand"] = g.expandRef(t, depth-1)
		}
		if rel.Cardinality == schema.Many {
			spec["filter"] = g.filterRef(t)
			spec["sort"] = g.sortSchema(t)
			spec["limit"] = map[string]any{"type": "integer", "minimum": 0, "maximum": lim.MaxExpandLimit,
				"default": lim.DefaultExpandLimit, "description": "0 — только total"}
		}
		desc := rel.Description
		if desc == "" {
			desc = fmt.Sprintf("связь «%s» → %s", cardinality(rel.Cardinality), rel.Target)
		}
		props[rel.Name] = obj(spec, "description", desc)
	}
	g.defs[name] = obj(props, "description", "Вложенные связи в том же ответе (вместо отдельных вызовов).")
	return ref(name)
}

func cardinality(c schema.Cardinality) string {
	if c == schema.Many {
		return "много"
	}
	return "один"
}

// --- aggregate ---

func (g *schemaGen) aggregateSchema(e *schema.Entity, lim schema.Limits) map[string]any {
	var groupable, numeric, dates []string
	for _, path := range g.reg.Paths(e, pathDepth) {
		p, err := g.reg.ResolvePath(e, path)
		if err != nil || !p.Field.Groupable {
			continue
		}
		groupable = append(groupable, path)
		switch p.Field.Type {
		case schema.Integer, schema.Number:
			numeric = append(numeric, path)
		case schema.Date, schema.DateTime:
			dates = append(dates, path)
		}
	}
	// метрики по числам — и по негруппируемым числовым полям сущности
	for _, f := range e.Fields {
		if (f.Type == schema.Integer || f.Type == schema.Number) && f.Deprecated == "" && !slices.Contains(numeric, f.Name) {
			numeric = append(numeric, f.Name)
		}
	}
	strEnum := func(v []string) map[string]any {
		return map[string]any{"type": "array", "uniqueItems": true, "items": map[string]any{"type": "string", "enum": v}}
	}
	groupItem := []any{map[string]any{"type": "string", "enum": groupable}}
	if len(dates) > 0 {
		groupItem = append(groupItem, obj(map[string]any{
			"field": map[string]any{"type": "string", "enum": dates},
			"by":    map[string]any{"type": "string", "enum": []string{"day", "week", "month", "quarter", "year"}},
		}, "required", []string{"field", "by"}))
	}
	metrics := map[string]any{"count": map[string]any{"type": "boolean"}}
	if len(numeric) > 0 {
		for _, fn := range []string{"sum", "avg", "min", "max"} {
			metrics[fn] = strEnum(numeric)
		}
	}
	if len(groupable) > 0 {
		metrics["count_distinct"] = strEnum(groupable)
	}
	return obj(map[string]any{
		"group_by": map[string]any{"type": "array", "items": map[string]any{"anyOf": groupItem}},
		"metrics":  obj(metrics),
		"sort": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "по ключам группировки или метрикам: -count, avg_<поле>"},
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": lim.MaxGroups, "default": lim.DefaultLimit},
	}, "description", "Посчитать или сгруппировать на сервере вместо выгрузки строк. Нельзя вместе с fields, expand, sort, limit, cursor.")
}

// --- ответ ---

func (g *schemaGen) output(e *schema.Entity) map[string]any {
	nullableInt := map[string]any{"type": []string{"integer", "null"}}
	groups := map[string]any{"type": "array", "items": map[string]any{"type": "object",
		"properties": map[string]any{"key": map[string]any{"type": "object"}, "count": map[string]any{"type": "integer"}},
		"required":   []string{"key"}}}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items":        map[string]any{"type": "array", "items": g.record(e, 1+g.reg.LimitsOf(e).MaxExpandDepth, map[string]bool{})},
			"total":        nullableInt,
			"returned":     map[string]any{"type": "integer"},
			"truncated":    map[string]any{"type": "boolean"},
			"next_cursor":  map[string]any{"type": "string"},
			"notes":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"groups":       groups,
			"total_groups": map[string]any{"type": "integer"},
		},
		"required": []string{"truncated", "notes"},
	}
}

// record — запись сущности в ответе: все поля необязательны, связи — вложенные объекты или {items,total,truncated}.
func (g *schemaGen) record(e *schema.Entity, depth int, seen map[string]bool) map[string]any {
	props := map[string]any{}
	for i := range e.Fields {
		f := &e.Fields[i]
		if f.Deprecated == "" {
			props[f.Name] = g.outScalar(f)
		}
	}
	if depth > 0 {
		for _, rel := range e.Relations {
			t, ok := g.reg.Entity(rel.Target)
			if !ok {
				continue
			}
			child := g.record(t, depth-1, seen)
			if rel.Cardinality == schema.Many {
				props[rel.Name] = map[string]any{"type": "object", "properties": map[string]any{
					"items":     map[string]any{"type": "array", "items": child},
					"total":     map[string]any{"type": []string{"integer", "null"}},
					"truncated": map[string]any{"type": "boolean"},
				}}
			} else {
				child["type"] = []string{"object", "null"}
				props[rel.Name] = child
			}
		}
	}
	return map[string]any{"type": "object", "properties": props}
}

// --- описание ---

func (g *schemaGen) description(e *schema.Entity, tz string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(e.Description))
	if e.Rows != nil {
		b.WriteString(" Видны только записи, доступные вам в системе.")
	}
	var rels []string
	for _, rel := range e.Relations {
		rels = append(rels, rel.Name)
	}
	if len(rels) > 0 {
		fmt.Fprintf(&b, " В одном вызове: поля связей через точку, expand (%s), фильтр через связи (any, none, count).",
			strings.Join(rels, ", "))
	}
	var dicts []string
	for _, f := range e.Fields {
		if f.Dictionary != nil {
			dicts = append(dicts, f.Name)
		}
	}
	if len(dicts) > 0 {
		fmt.Fprintf(&b, " Справочники (%s) фильтруются по названию.", strings.Join(dicts, ", "))
	}
	b.WriteString(" Чтобы посчитать или сгруппировать — aggregate, не выгружайте строки. Для многих записей по ключам — ids одним вызовом.")
	fmt.Fprintf(&b, " Даты — в часовом поясе %s.", tz)
	if len(e.Examples) > 0 {
		ex := e.Examples[0]
		fmt.Fprintf(&b, " Пример: «%s» → %s", ex.Question, ex.Arguments)
	}
	return b.String()
}

func (e *Engine) zone() string {
	if e.Location == nil {
		return "Asia/Bishkek"
	}
	return e.Location.String()
}
