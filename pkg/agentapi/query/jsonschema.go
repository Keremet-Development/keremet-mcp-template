package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

// Описания инструментов уходят модели в каждом запросе, поэтому схема *_query плоская:
//   - во входной схеме перечислены только пути глубины 1 (enum у fields);
//   - операторы, синтаксис условий и дат — один раз, в описании filter;
//   - связи в filter и expand — открытые объекты со ссылкой на инструмент цели, без рекурсивных $defs;
//   - outputSchema без развёртки записей.
//
// Остальное (пути глубже, операторы, условия на связи) проверяет компилятор запроса и отвечает ошибкой
// с подсказкой — модель исправит вызов. Пределы размера — пакет toolsize.

// schemaPathDepth — глубина путей, перечисленных во входной схеме. Сервер принимает и глубже (Limits).
const schemaPathDepth = 1

// maxListedValues — статический справочник до стольких значений перечисляется в описании filter;
// длиннее — сервер ищет по названию сам.
const maxListedValues = 8

// shortModeAt — схема длиннее (символов) строится в коротком режиме: пути — только текстом в описании.
const shortModeAt = 5000

const filterSyntax = `{"поле": значение | {"оператор": значение}}, ключи — И; поля — из fields и глубже через точку; ` +
	`and, or: [условия]; not. Операторы: eq ne gt gte lt lte in nin between is_null contains starts_with search. ` +
	`Даты: ISO, today, -7d, start_of_month… Связь: {"any"|"none": условие}, у «много» и {"count": {"gte": N}}.`

// Tool — описание инструмента *_query для регистрации в MCP.
type Tool struct {
	Name         string
	Entity       string
	Title        string
	Description  string
	InputSchema  map[string]any
	OutputSchema map[string]any
	// Short — схема не уложилась в предел и построена в коротком режиме (без enum путей): реестр
	// стоит упростить или разбить. Адаптер пишет предупреждение при старте.
	Short bool
}

// Size — размер описания так, как его считает платформа: name + description + inputSchema (JSON), в символах.
func Size(name, description string, input any) int {
	b, _ := json.Marshal(input)
	return utf8.RuneCountInString(name) + utf8.RuneCountInString(description) + utf8.RuneCount(b)
}

// Tools — инструменты всех корневых сущностей (с Tool) в порядке добавления.
func (e *Engine) Tools() []Tool {
	var out []Tool
	for _, ent := range e.Registry.Entities() {
		if ent.Tool == "" {
			continue
		}
		g := &schemaGen{reg: e.Registry}
		t := Tool{
			Name:         ent.Tool,
			Entity:       ent.Name,
			Title:        ent.Title,
			Description:  g.description(ent, e.zone()),
			InputSchema:  g.input(ent, false),
			OutputSchema: output(),
		}
		if Size(t.Name, t.Description, t.InputSchema) > shortModeAt {
			t.InputSchema, t.Short = g.input(ent, true), true
		}
		out = append(out, t)
	}
	return out
}

type schemaGen struct {
	reg *schema.Registry
}

func (g *schemaGen) input(e *schema.Entity, short bool) map[string]any {
	lim := g.reg.LimitsOf(e)
	key, _ := e.Field(e.Key)
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ids": map[string]any{"type": "array", "items": map[string]any{"type": fieldJSONType(key.Type)}, "maxItems": lim.MaxIDs,
				"description": "Записи по ключам — одним вызовом."},
			"fields": g.fieldsSchema(e, short),
			"filter": g.filterSchema(e),
			"expand": g.expandSchema(e, lim),
			"sort":   sortSchema(e),
			"limit": map[string]any{"type": "integer", "minimum": 0, "maximum": lim.MaxLimit, "default": lim.DefaultLimit,
				"description": "0 — только total."},
			"cursor":    map[string]any{"type": "string", "description": "next_cursor прошлого ответа."},
			"aggregate": aggregateSchema(lim),
		},
		"additionalProperties": false,
	}
}

// --- поля ---

func (g *schemaGen) fieldsSchema(e *schema.Entity, short bool) map[string]any {
	paths := g.reg.Paths(e, schemaPathDepth)
	def := fmt.Sprintf("Нет — %s.", strings.Join(defaultFields(e), ", "))
	if short {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "Поля: " + strings.Join(paths, ", ") + ". " + def}
	}
	return map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": paths}, "description": def}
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

func sortSchema(e *schema.Entity) map[string]any {
	var keys []string
	for _, f := range e.Fields {
		if f.Sortable && f.Deprecated == "" {
			keys = append(keys, f.Name)
		}
	}
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"},
		"description": strings.Join(keys, ", ") + "; «-поле» — по убыванию."}
}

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

func staticLabels(f *schema.Field, lang string) []string {
	st, ok := f.Dictionary.(schema.Static)
	if !ok || len(st) > maxListedValues {
		return nil
	}
	out := make([]string, len(st))
	for i, v := range st {
		out[i] = v.Label(lang)
	}
	return out
}

// --- фильтр ---

func (g *schemaGen) filterSchema(e *schema.Entity) map[string]any {
	var closed, search, dicts []string
	for _, path := range g.reg.Paths(e, schemaPathDepth) {
		p, err := g.reg.ResolvePath(e, path)
		if err != nil {
			continue
		}
		f := p.Field
		switch {
		case !f.Filterable:
			closed = append(closed, path)
			continue
		case f.Searchable:
			search = append(search, path)
		}
		if f.Dictionary != nil && !strings.Contains(path, ".") {
			if labels := staticLabels(f, g.reg.Language); labels != nil {
				dicts = append(dicts, path+": "+strings.Join(labels, "|"))
			} else {
				dicts = append(dicts, path)
			}
		}
	}
	text := filterSyntax
	if len(closed) > 0 {
		text += " Нельзя: " + strings.Join(closed, ", ") + "."
	}
	if len(search) > 0 {
		text += " search: " + strings.Join(search, ", ") + "."
	}
	if len(dicts) > 0 {
		text += " Справочники — по названию: " + strings.Join(dicts, "; ") + "."
	}
	props := map[string]any{}
	for _, rel := range e.Relations {
		if rel.Cardinality == schema.Many {
			props[rel.Name] = map[string]any{"type": "object", "description": g.about(rel.Target)}
		}
	}
	return map[string]any{"type": "object", "properties": props, "additionalProperties": true, "description": text}
}

// about — цель связи для модели: инструмент, если есть, иначе имя сущности.
func (g *schemaGen) about(target string) string {
	if t, ok := g.reg.Entity(target); ok && t.Tool != "" {
		return t.Tool
	}
	return target
}

// --- expand ---

func (g *schemaGen) expandSchema(e *schema.Entity, lim schema.Limits) map[string]any {
	props := map[string]any{}
	for _, rel := range e.Relations {
		desc := g.about(rel.Target)
		if rel.Cardinality == schema.Many {
			desc += ", много"
		}
		if rel.Description != "" {
			desc = rel.Description + "; " + desc
		}
		props[rel.Name] = map[string]any{"type": "object", "description": desc}
	}
	return map[string]any{"type": "object", "properties": props, "additionalProperties": false,
		"description": fmt.Sprintf(`{"связь": {"fields": [...], "expand": {...}}}, до %d уровней; у «много» и filter, sort, limit ≤%d.`,
			lim.MaxExpandDepth, lim.MaxExpandLimit)}
}

// --- aggregate ---

func aggregateSchema(lim schema.Limits) map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"group_by": map[string]any{"type": "array", "items": map[string]any{"anyOf": []any{
			map[string]any{"type": "string"}, map[string]any{"type": "object"}}},
			"description": `поля или {"field": дата, "by": day|week|month|quarter|year}`},
		"metrics": map[string]any{"type": "object",
			"description": `{"count": true, "count_distinct"|"sum"|"avg"|"min"|"max": [поля]}`},
		"sort":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "-count, sum_<поле>…"},
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": lim.MaxGroups},
	}, "additionalProperties": false, "description": "Подсчёт на сервере вместо выгрузки строк."}
}

// --- ответ ---

// output — оболочка ответа; записи без развёртки (их поля описаны во входной схеме).
func output() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items":        map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"total":        map[string]any{"type": []string{"integer", "null"}},
			"returned":     map[string]any{"type": "integer"},
			"truncated":    map[string]any{"type": "boolean"},
			"next_cursor":  map[string]any{"type": "string"},
			"notes":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"groups":       map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"total_groups": map[string]any{"type": "integer"},
		},
		"required": []string{"truncated", "notes"},
	}
}

// --- описание ---

func (g *schemaGen) description(e *schema.Entity, tz string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(e.Description))
	if e.Rows != nil {
		b.WriteString(" Только доступные вам записи.")
	}
	fmt.Fprintf(&b, " Связи, подсчёт (aggregate), пакет по ключам (ids) — в одном вызове. Даты — %s.", tz)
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
