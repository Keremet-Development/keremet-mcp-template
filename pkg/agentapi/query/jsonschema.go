package query

import (
	"embed"
	"strconv"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/toolsize"
)

// Описания инструментов уходят модели в каждом запросе, поэтому схема *_query плоская:
//   - во входной схеме перечислены только пути глубины 1 (enum у fields);
//   - операторы, синтаксис условий и дат — один раз, в описании filter;
//   - связи в filter и expand — открытые объекты со ссылкой на инструмент цели, без рекурсивных $defs;
//   - без outputSchema (необязательна; ответ — structuredContent и текст).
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

const filterSyntax = `{"поле": значение | {"оп": значение}}, ключи — И; поля из fields, глубже — через точку; and, or: [...]; not. ` +
	`оп: eq ne gt gte lt lte in nin between is_null contains starts_with search. Даты: ISO, ДД.ММ.ГГГГ, today, -7d, start_of_month. ` +
	`Связь: {"any"|"none": {...}}, у «много» и {"count": {"gte": N}}.`

//go:embed i18n/*.json
var textsFS embed.FS

// texts — переводы текстов генератора (ky, en); тексты сущностей — Engine.Texts сервера.
var texts = i18n.MustLoad(textsFS, "i18n")

// Tool — описание инструмента *_query для регистрации в MCP.
type Tool struct {
	Name        string
	Entity      string
	Title       string
	Description string
	InputSchema map[string]any
	// OutputSchema — не задаётся: поле необязательное, а платформа считает размер инструмента целиком.
	OutputSchema map[string]any
	// Short — схема не уложилась в предел и построена в коротком режиме (без enum путей): реестр
	// стоит упростить или разбить. Адаптер пишет предупреждение при старте.
	Short bool
}

// Size — размер для выбора короткого режима: name, description и inputSchema так, как их считает платформа
// (toolsize.JSONLen).
func Size(name, description string, input any) int {
	return toolsize.JSONLen(map[string]any{"name": name, "description": description, "inputSchema": input})
}

// Tools — инструменты всех корневых сущностей (с Tool) в порядке добавления, по-русски.
func (e *Engine) Tools() []Tool { return e.ToolsIn(i18n.RU) }

// ToolsIn — инструменты на языке l: тексты генератора — из каталога библиотеки, тексты сущностей
// (Title, Description, вопросы примеров, описания связей) — из Engine.Texts.
func (e *Engine) ToolsIn(l i18n.Lang) []Tool {
	cat := texts.Merge(e.Texts)
	var out []Tool
	for _, ent := range e.Registry.Entities() {
		if ent.Tool == "" {
			continue
		}
		g := &schemaGen{reg: e.Registry, lang: l, cat: cat}
		t := Tool{
			Name:        ent.Tool,
			Entity:      ent.Name,
			Title:       cat.T(l, ent.Title),
			Description: g.description(ent, e.zone()),
			InputSchema: g.input(ent, false),
		}
		if Size(t.Name, t.Description, t.InputSchema) > shortModeAt {
			t.InputSchema, t.Short = g.input(ent, true), true
		}
		out = append(out, t)
	}
	return out
}

type schemaGen struct {
	reg  *schema.Registry
	lang i18n.Lang
	cat  i18n.Catalog
}

func (g *schemaGen) t(ru string, pairs ...string) string { return g.cat.T(g.lang, ru, pairs...) }

func (g *schemaGen) input(e *schema.Entity, short bool) map[string]any {
	lim := g.reg.LimitsOf(e)
	key, _ := e.Field(e.Key)
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ids":       map[string]any{"type": "array", "items": map[string]any{"type": fieldJSONType(key.Type)}, "maxItems": lim.MaxIDs},
			"fields":    g.fieldsSchema(e, short),
			"filter":    g.filterSchema(e),
			"expand":    g.expandSchema(e, lim),
			"sort":      g.sortSchema(e),
			"limit":     map[string]any{"type": "integer", "maximum": lim.MaxLimit, "description": g.t("0 — только total.")},
			"cursor":    map[string]any{"type": "string"},
			"aggregate": g.aggregateSchema(lim),
		},
		"additionalProperties": false,
	}
}

// --- поля ---

func (g *schemaGen) fieldsSchema(e *schema.Entity, short bool) map[string]any {
	paths := g.reg.Paths(e, schemaPathDepth)
	def := g.t("Нет — {list}.", "{list}", strings.Join(defaultFields(e), ", "))
	if short {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": g.t("Поля: {list}.", "{list}", strings.Join(paths, ", ")) + " " + def}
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

func (g *schemaGen) sortSchema(e *schema.Entity) map[string]any {
	var keys []string
	for _, f := range e.Fields {
		if f.Sortable && f.Deprecated == "" {
			keys = append(keys, f.Name)
		}
	}
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"},
		"description": g.t("{list}; «-поле» — по убыванию.", "{list}", strings.Join(keys, ", "))}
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

func staticLabels(f *schema.Field, lang i18n.Lang) []string {
	st, ok := f.Dictionary.(schema.Static)
	if !ok || len(st) > maxListedValues {
		return nil
	}
	out := make([]string, len(st))
	for i, v := range st {
		out[i] = v.Label(string(lang))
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
			if labels := staticLabels(f, g.lang); labels != nil {
				dicts = append(dicts, path+": "+strings.Join(labels, "|"))
			} else {
				dicts = append(dicts, path)
			}
		}
	}
	text := g.t(filterSyntax)
	if len(closed) > 0 {
		text += " " + g.t("Нельзя: {list}.", "{list}", strings.Join(closed, ", "))
	}
	if len(search) > 0 {
		text += " search: " + strings.Join(search, ", ") + "."
	}
	if len(dicts) > 0 {
		text += " " + g.t("Справочники — по названию: {list}.", "{list}", strings.Join(dicts, "; "))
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
			desc += g.t(", много")
		}
		if rel.Description != "" {
			desc = g.t(rel.Description) + "; " + desc
		}
		props[rel.Name] = map[string]any{"type": "object", "description": desc}
	}
	return map[string]any{"type": "object", "properties": props, "additionalProperties": false,
		"description": g.t(`{"связь": {"fields": [...], "expand": {...}}}, до {depth} уровней; у «много» и filter, sort, limit ≤{limit}.`,
			"{depth}", strconv.Itoa(lim.MaxExpandDepth), "{limit}", strconv.Itoa(lim.MaxExpandLimit))}
}

// --- aggregate ---

// aggregateSchema — формат одним описанием с примером: по журналу платформы модель путала вложенность
// ({"by": …, "op": "count"}, metrics списком), а не названия ключей.
func (g *schemaGen) aggregateSchema(lim schema.Limits) map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"group_by": map[string]any{"type": "array"},
		"metrics":  map[string]any{"type": "object"},
		"sort":     map[string]any{"type": "array"},
		"limit":    map[string]any{"type": "integer", "maximum": lim.MaxGroups},
	}, "additionalProperties": false,
		"description": g.t(aggregateHelp)}
}

const aggregateHelp = `Подсчёт на сервере вместо выгрузки строк: {"group_by": [поле | {"field": дата, "by": "month"}], ` +
	`"metrics": {"count": true, "sum"|"avg"|"min"|"max"|"count_distinct": [поля]}, "sort": ["-count"]}. ` +
	`Пример: {"group_by": ["state.name"], "metrics": {"count": true}}`

// --- описание ---

func (g *schemaGen) description(e *schema.Entity, tz string) string {
	var b strings.Builder
	b.WriteString(g.t(strings.TrimSpace(e.Description)))
	if e.Rows != nil {
		b.WriteString(" " + g.t("Только доступные вам записи."))
	}
	b.WriteString(" " + g.t("Даты — {tz}.", "{tz}", tz))
	if len(e.Examples) > 0 {
		ex := e.Examples[0]
		b.WriteString(" " + g.t("Пример: «{q}» → {args}", "{q}", g.t(ex.Question), "{args}", ex.Arguments))
	}
	return b.String()
}

func (e *Engine) zone() string {
	if e.Location == nil {
		return "Asia/Bishkek"
	}
	return e.Location.String()
}
