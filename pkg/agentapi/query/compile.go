package query

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// node — уровень выборки: сущность, её поля и вложенные связи.
type node struct {
	ent *schema.Entity
	rel *schema.Relation // nil — корень

	fields   []string         // выбранные свои поля (порядок как в запросе)
	children map[string]*node // связи по имени
	order    []string         // порядок связей

	filter expr.Node // фильтр модели (для корня и связей «много»), вместе с правами — в exec
	sort   []source.SortKey
	limit  int
}

func (n *node) hasField(f string) bool { return slices.Contains(n.fields, f) }

func (n *node) addField(f string) {
	if !n.hasField(f) {
		n.fields = append(n.fields, f)
	}
}

func (n *node) child(rel *schema.Relation, target *schema.Entity) *node {
	if c, ok := n.children[rel.Name]; ok {
		return c
	}
	if n.children == nil {
		n.children = map[string]*node{}
	}
	c := &node{ent: target, rel: rel}
	n.children[rel.Name] = c
	n.order = append(n.order, rel.Name)
	return c
}

// plan — проверенный запрос.
type plan struct {
	root   *node
	agg    *aggPlan
	cursor *cursorState
	// fingerprint — отпечаток фильтра и сортировки для курсора.
	fingerprint string

	classification schema.Classification
	notes          []string
	filterKeys     []string
}

type visKey struct{ entity, field string }

// compiler проверяет запрос по схеме и правам вызывающего.
type compiler struct {
	ctx context.Context
	c   caller.Caller
	reg *schema.Registry
	lim schema.Limits
	now time.Time

	invalid    *apierr.Error // ошибки аргументов копятся, чтобы модель исправила всё сразу
	fatal      *apierr.Error // отказ в правах или слишком сложно — сразу
	vis        map[visKey]schema.Visibility
	access     map[string]bool
	scopes     map[string]expr.Node
	nodes      int
	notes      []string
	cls        schema.Classification
	filterKeys map[string]bool
}

func (cp *compiler) violation(field, description string, suggestions ...string) {
	if cp.invalid == nil {
		cp.invalid = apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidValue, "Неверные аргументы.").
			WithHint("Исправьте перечисленное и повторите.")
	}
	cp.invalid.WithViolation(field, description, suggestions...)
}

func (cp *compiler) reasonViolation(reason, field, description string, suggestions ...string) {
	cp.violation(field, description, suggestions...)
	// причина — по первой ошибке: по ней ветвится код в песочнице
	if len(cp.invalid.Details.FieldViolations) == 1 {
		cp.invalid.Reason = reason
		cp.invalid.Message = description + "."
		if field != "" {
			cp.invalid.Message = field + ": " + description + "."
		}
	}
}

func (cp *compiler) fail(e *apierr.Error) {
	if cp.fatal == nil {
		cp.fatal = e
	}
}

func (cp *compiler) err() error {
	if cp.fatal != nil {
		return cp.fatal
	}
	if cp.invalid != nil {
		if n := len(cp.invalid.Details.FieldViolations); n > 1 {
			cp.invalid.Message = fmt.Sprintf("Неверные аргументы (%d).", n)
		}
		return cp.invalid
	}
	return nil
}

// canQuery — доступ к сущности (кэш на запрос).
func (cp *compiler) canQuery(e *schema.Entity) bool {
	if ok, seen := cp.access[e.Name]; seen {
		return ok
	}
	ok := false
	switch {
	case cp.c.IsSuper():
		ok = true // суперроль клиента читает всё
	case e.Access != nil:
		var err error
		ok, err = e.Access.CanQuery(cp.ctx, cp.c, e.Name)
		if err != nil {
			cp.fail(apierr.As(err))
			return false
		}
	case e.Public:
		ok = true
	default:
		ok = cp.c.User != nil
	}
	if ok && !e.Public && cp.c.User == nil && e.Access == nil {
		ok = false
	}
	cp.access[e.Name] = ok
	if ok {
		cp.cls = schema.MaxClassification(cp.cls, e.Classification)
	}
	return ok
}

func (cp *compiler) requireAccess(e *schema.Entity, at string) bool {
	if cp.canQuery(e) {
		return true
	}
	if cp.fatal == nil {
		what := "этим данным"
		if at != "" {
			what = "данным «" + at + "»"
		}
		cp.fail(apierr.New(apierr.PermissionDenied, apierr.ReasonForbiddenField, "Нет доступа к "+what+".").
			WithHint("Не обходите ограничение: скажите человеку, что эти данные ему недоступны."))
	}
	return false
}

// visibility — видимость поля (кэш на запрос).
func (cp *compiler) visibility(e *schema.Entity, f *schema.Field) schema.Visibility {
	if f.Visibility == nil {
		return schema.Visible
	}
	k := visKey{e.Name, f.Name}
	if v, ok := cp.vis[k]; ok {
		return v
	}
	v, err := f.Visibility.Visibility(cp.ctx, cp.c, e.Name, f.Name)
	if err != nil {
		cp.fail(apierr.As(err))
		v = schema.Hidden
	}
	cp.vis[k] = v
	return v
}

func (cp *compiler) forbidden(at string) {
	cp.fail(apierr.New(apierr.PermissionDenied, apierr.ReasonForbiddenField, at+": поле недоступно.").
		WithHint("Уберите его из запроса; не пытайтесь узнать значение другим способом."))
}

// scope — область строк сущности для вызывающего (кэш на запрос).
func (cp *compiler) scope(e *schema.Entity) expr.Node {
	if s, ok := cp.scopes[e.Name]; ok {
		return s
	}
	var s expr.Node
	if e.Rows != nil && !cp.c.IsSuper() {
		var err error
		s, err = e.Rows.Scope(cp.ctx, cp.c, e.Name)
		if err != nil {
			cp.fail(apierr.As(err))
			s = expr.Const(false)
		}
	}
	s = expr.Simplify(s)
	cp.scopes[e.Name] = s
	return s
}

// resolveField — путь к полю с проверкой прав на каждом шаге.
func (cp *compiler) resolveField(e *schema.Entity, path, at string) (schema.Path, bool) {
	p, err := cp.reg.ResolvePath(e, path)
	if err != nil {
		var up *schema.ErrUnknownPath
		if errorsAs(err, &up) {
			suggest := schema.Suggest(cp.reg.Paths(e, 1), path, 5)
			cp.reasonViolation(apierr.ReasonUnknownField, at, up.Error(), suggest...)
			return schema.Path{}, false
		}
		cp.violation(at, err.Error())
		return schema.Path{}, false
	}
	for _, ent := range p.Entities[1:] {
		if !cp.requireAccess(ent, path) {
			return schema.Path{}, false
		}
	}
	return p, true
}

// --- выбор полей и expand ---

func (cp *compiler) selection(n *node, fields []string, at string, depth int) {
	if len(fields) == 0 {
		fields = n.ent.DefaultFields
		if len(fields) == 0 {
			fields = n.ent.FieldNames()
		}
		// поля по умолчанию: недоступные молча пропускаем — модель их не просила
		for _, f := range fields {
			p, err := cp.reg.ResolvePath(n.ent, f)
			if err != nil || !cp.pathVisible(p) {
				continue
			}
			cp.addPath(n, p, depth)
		}
		n.addField(n.ent.Key)
		return
	}
	for i, f := range fields {
		fat := fmt.Sprintf("%s[%d]", at, i)
		p, ok := cp.resolveField(n.ent, f, fat)
		if !ok {
			continue
		}
		if p.Field.Deprecated != "" {
			repl := p.Field.Deprecated
			cp.notes = append(cp.notes, fmt.Sprintf("Поле %s устарело, используйте %s.", f, repl))
			rp, err := cp.reg.ResolvePath(p.Last(), repl)
			if err == nil {
				p.Field = rp.Field
			}
		}
		if len(p.Relations)+depth > cp.lim.MaxExpandDepth {
			cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
				fmt.Sprintf("%s: слишком глубокий путь (не больше %d связей).", f, cp.lim.MaxExpandDepth)).
				WithRetry(false, 0).WithLimits(map[string]any{"max_expand_depth": cp.lim.MaxExpandDepth}))
			continue
		}
		if cp.visibility(p.Last(), p.Field) == schema.Hidden {
			cp.forbidden(f)
			continue
		}
		cp.addPath(n, p, depth)
	}
	n.addField(n.ent.Key)
}

func (cp *compiler) pathVisible(p schema.Path) bool {
	for _, ent := range p.Entities {
		if !cp.canQuery(ent) {
			return false
		}
	}
	return cp.visibility(p.Last(), p.Field) != schema.Hidden
}

func (cp *compiler) addPath(n *node, p schema.Path, depth int) {
	cur := n
	for i, rel := range p.Relations {
		cur = cur.child(rel, p.Entities[i+1])
		cur.addField(cur.ent.Key)
	}
	cur.addField(p.Field.Name)
	cp.cls = schema.MaxClassification(cp.cls, p.Field.Classification)
	_ = depth // глубину проверил вызывающий
}

func (cp *compiler) expand(n *node, specs map[string]*ExpandSpec, at string, depth int) {
	names := make([]string, 0, len(specs))
	for k := range specs {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := specs[name]
		rat := at + "." + name
		rel, ok := n.ent.Relation(name)
		if !ok {
			var rels []string
			for _, r := range n.ent.Relations {
				rels = append(rels, r.Name)
			}
			cp.reasonViolation(apierr.ReasonUnknownField, rat, "нет такой связи", schema.Suggest(rels, name, 5)...)
			continue
		}
		if depth+1 > cp.lim.MaxExpandDepth {
			cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
				fmt.Sprintf("%s: слишком глубокий expand (не больше %d уровней).", rat, cp.lim.MaxExpandDepth)).
				WithRetry(false, 0).WithLimits(map[string]any{"max_expand_depth": cp.lim.MaxExpandDepth}))
			continue
		}
		target, _ := cp.reg.Entity(rel.Target)
		if !cp.requireAccess(target, name) {
			continue
		}
		if spec == nil {
			spec = &ExpandSpec{}
		}
		child := n.child(rel, target)
		cp.selection(child, spec.Fields, rat+".fields", depth+1)
		if rel.Cardinality == schema.One {
			if spec.Filter != nil || spec.Sort != nil || spec.Limit != nil {
				cp.violation(rat, "у связи «один» нет filter, sort и limit — только fields и expand")
			}
		} else {
			child.filter = cp.filter(target, spec.Filter, rat+".filter")
			child.sort = cp.sortKeys(target, spec.Sort, rat+".sort")
			lim, err := intArg(spec.Limit, cp.lim.DefaultExpandLimit, cp.lim.MaxExpandLimit, rat+".limit", 0)
			if err != nil {
				cp.reasonViolation(apierr.ReasonInvalidValue, rat+".limit", err.Error())
			}
			child.limit = lim
		}
		if spec.Expand != nil {
			cp.expand(child, spec.Expand, rat+".expand", depth+1)
		}
	}
}

// --- сортировка ---

func (cp *compiler) sortKeys(e *schema.Entity, keys []string, at string) []source.SortKey {
	if len(keys) == 0 {
		keys = e.DefaultSort
	}
	var out []source.SortKey
	seen := map[string]bool{}
	for i, k := range keys {
		kat := fmt.Sprintf("%s[%d]", at, i)
		desc := strings.HasPrefix(k, "-")
		name := strings.TrimPrefix(strings.TrimPrefix(k, "-"), "+")
		f, ok := e.Field(name)
		if !ok {
			var sortable []string
			for _, f := range e.Fields {
				if f.Sortable {
					sortable = append(sortable, f.Name)
				}
			}
			cp.reasonViolation(apierr.ReasonUnknownField, kat, fmt.Sprintf("у %s нет поля %q для сортировки", e.Name, name),
				schema.Suggest(sortable, name, 5)...)
			continue
		}
		// сначала права: о скрытом поле не сообщаем даже то, можно ли по нему сортировать
		if cp.visibility(e, f) != schema.Visible {
			cp.forbidden(name)
			continue
		}
		if !f.Sortable {
			cp.reasonViolation(apierr.ReasonFieldNotSortable, kat, fmt.Sprintf("по полю %q сортировать нельзя", name))
			continue
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, source.SortKey{Field: name, Desc: desc})
		}
	}
	if !seen[e.Key] {
		out = append(out, source.SortKey{Field: e.Key})
	}
	return out
}

// --- фильтр ---

func (cp *compiler) filter(e *schema.Entity, m map[string]any, at string) expr.Node {
	if m == nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var nodes []expr.Node
	for _, k := range keys {
		if n := cp.filterEntry(e, k, m[k], at+"."+k); n != nil {
			nodes = append(nodes, n)
		}
	}
	return expr.Conj(nodes...)
}

func (cp *compiler) countNode() bool {
	cp.nodes++
	if cp.nodes > cp.lim.MaxFilterNodes {
		cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
			fmt.Sprintf("Слишком сложный фильтр (больше %d условий).", cp.lim.MaxFilterNodes)).
			WithRetry(false, 0).WithHint("Упростите фильтр.").
			WithLimits(map[string]any{"max_filter_nodes": cp.lim.MaxFilterNodes}))
		return false
	}
	return true
}

func (cp *compiler) filterEntry(e *schema.Entity, key string, v any, at string) expr.Node {
	switch key {
	case "and", "or":
		list, ok := v.([]any)
		if !ok {
			cp.reasonViolation(apierr.ReasonInvalidValue, at, "ожидается массив условий")
			return nil
		}
		var nodes []expr.Node
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				cp.reasonViolation(apierr.ReasonInvalidValue, fmt.Sprintf("%s[%d]", at, i), "ожидается объект условия")
				continue
			}
			if n := cp.filter(e, m, fmt.Sprintf("%s[%d]", at, i)); n != nil {
				nodes = append(nodes, n)
			}
		}
		if key == "and" {
			return expr.Conj(nodes...)
		}
		if len(nodes) == 0 {
			return nil
		}
		return expr.Or(nodes)
	case "not":
		m, ok := v.(map[string]any)
		if !ok {
			cp.reasonViolation(apierr.ReasonInvalidValue, at, "ожидается объект условия")
			return nil
		}
		inner := cp.filter(e, m, at)
		if inner == nil {
			return nil
		}
		return expr.Not{Node: inner}
	}

	if !cp.countNode() {
		return nil
	}
	cp.filterKeys[key] = true

	// связь целиком: {"candidates": {"any": {...}}}
	if rel, ok := e.Relation(key); ok {
		return cp.relationFilter(e, rel, v, at)
	}

	p, ok := cp.resolveField(e, key, at)
	if !ok {
		return nil
	}
	f, owner := p.Field, p.Last()
	if !f.Filterable {
		var filterable []string
		for _, ff := range owner.Fields {
			if ff.Filterable {
				filterable = append(filterable, ff.Name)
			}
		}
		cp.reasonViolation(apierr.ReasonFieldNotFilterable, at, fmt.Sprintf("по полю %q фильтровать нельзя", key), filterable...)
		return nil
	}
	vis := cp.visibility(owner, f)
	if vis == schema.Hidden {
		cp.forbidden(key)
		return nil
	}
	n := cp.comparison(owner, f, v, at, vis == schema.Masked)
	if n == nil {
		return nil
	}
	// путь через связи «один» — вложенные Rel(any), с правами каждой цели
	for i := len(p.Relations) - 1; i >= 0; i-- {
		rel, target := p.Relations[i], p.Entities[i+1]
		n = expr.Rel{Relation: rel.Name, Target: target.Name, LocalKey: rel.LocalKey, TargetKey: rel.TargetKey,
			Quant: expr.Any, Filter: expr.Conj(n, cp.scope(target)), TargetSource: target.Source}
	}
	return n
}

func (cp *compiler) relationFilter(e *schema.Entity, rel *schema.Relation, v any, at string) expr.Node {
	target, _ := cp.reg.Entity(rel.Target)
	if !cp.requireAccess(target, rel.Name) {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		cp.reasonViolation(apierr.ReasonInvalidValue, at, `ожидается {"any": {…}}, {"none": {…}} или {"count": {"gte": 1}}`)
		return nil
	}
	r := expr.Rel{Relation: rel.Name, Target: target.Name, LocalKey: rel.LocalKey, TargetKey: rel.TargetKey,
		TargetSource: target.Source}
	for q, body := range m {
		switch q {
		case "any", "none":
			sub, ok := body.(map[string]any)
			if !ok {
				cp.reasonViolation(apierr.ReasonInvalidValue, at+"."+q, "ожидается объект условия")
				return nil
			}
			r.Quant = expr.Quant(q)
			r.Filter = expr.Conj(cp.filter(target, sub, at+"."+q), cp.scope(target))
		case "count":
			if rel.Cardinality == schema.One {
				cp.reasonViolation(apierr.ReasonInvalidOperator, at+".count", "count — только у связи «много»")
				return nil
			}
			cm, ok := body.(map[string]any)
			if !ok || len(cm) != 1 {
				cp.reasonViolation(apierr.ReasonInvalidValue, at+".count", `ожидается {"оператор": число}, например {"gte": 10}`)
				return nil
			}
			for op, val := range cm {
				o := expr.Op(op)
				if !slices.Contains([]expr.Op{expr.Eq, expr.Ne, expr.Gt, expr.Gte, expr.Lt, expr.Lte}, o) {
					cp.reasonViolation(apierr.ReasonInvalidOperator, at+".count."+op, "для count — eq, ne, gt, gte, lt, lte")
					return nil
				}
				n, err := coerce(schema.Integer, val, cp.now)
				if err != nil {
					cp.reasonViolation(apierr.ReasonInvalidValue, at+".count."+op, err.Error())
					return nil
				}
				r.Quant, r.CountOp, r.CountValue = expr.Count, o, n.(int64)
			}
			r.Filter = cp.scope(target)
		default:
			cp.reasonViolation(apierr.ReasonInvalidOperator, at+"."+q, "для связи — any, none или count")
			return nil
		}
	}
	return r
}

func (cp *compiler) comparison(e *schema.Entity, f *schema.Field, v any, at string, masked bool) expr.Node {
	ops, isObj := v.(map[string]any)
	if !isObj {
		if list, ok := v.([]any); ok {
			ops = map[string]any{"in": list}
		} else {
			ops = map[string]any{"eq": v}
		}
	}
	if len(ops) == 0 {
		cp.reasonViolation(apierr.ReasonInvalidValue, at, "пустое условие")
		return nil
	}
	allowed := f.Type.Operators()
	names := make([]string, 0, len(ops))
	for k := range ops {
		names = append(names, k)
	}
	sort.Strings(names)
	var nodes []expr.Node
	for _, name := range names {
		op, val := expr.Op(name), ops[name]
		oat := at
		if isObj {
			oat = at + "." + name
		}
		if !slices.Contains(allowed, op) {
			cp.reasonViolation(apierr.ReasonInvalidOperator, oat, fmt.Sprintf("оператор %q не подходит к типу %s", name, f.Type), opNames(allowed)...)
			continue
		}
		if op == expr.Search && !f.Searchable {
			cp.reasonViolation(apierr.ReasonInvalidOperator, oat, "search у этого поля нет, используйте contains")
			continue
		}
		if masked && op != expr.IsNull {
			cp.forbidden(f.Name)
			return nil
		}
		value, ok := cp.operand(e, f, op, val, oat)
		if !ok {
			continue
		}
		nodes = append(nodes, expr.Cmp{Field: f.Name, Op: op, Value: value})
	}
	return expr.Conj(nodes...)
}

func (cp *compiler) operand(e *schema.Entity, f *schema.Field, op expr.Op, v any, at string) (any, bool) {
	switch op {
	case expr.IsNull:
		b, ok := v.(bool)
		if !ok {
			cp.reasonViolation(apierr.ReasonInvalidValue, at, "is_null — true или false")
		}
		return b, ok
	case expr.In, expr.Nin, expr.Between:
		list, ok := v.([]any)
		if !ok {
			cp.reasonViolation(apierr.ReasonInvalidValue, at, "ожидается массив")
			return nil, false
		}
		if op == expr.Between && len(list) != 2 {
			cp.reasonViolation(apierr.ReasonInvalidValue, at, "between — два значения [от, до]")
			return nil, false
		}
		if len(list) > cp.lim.MaxInList {
			cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
				fmt.Sprintf("%s: больше %d значений.", at, cp.lim.MaxInList)).WithRetry(false, 0).
				WithLimits(map[string]any{"max_in_list": cp.lim.MaxInList}))
			return nil, false
		}
		out := make([]any, 0, len(list))
		for i, item := range list {
			val, ok := cp.scalar(e, f, item, fmt.Sprintf("%s[%d]", at, i))
			if !ok {
				return nil, false
			}
			out = append(out, val)
		}
		return out, true
	}
	return cp.scalar(e, f, v, at)
}

func (cp *compiler) scalar(e *schema.Entity, f *schema.Field, v any, at string) (any, bool) {
	val, err := coerce(f.Type, v, cp.now)
	if err != nil {
		cp.reasonViolation(apierr.ReasonInvalidValue, at, err.Error())
		return nil, false
	}
	if f.Type != schema.Enum {
		return val, true
	}
	res, err := schema.Resolve(cp.ctx, f.Dictionary, val, cp.reg.Language)
	if err != nil {
		cp.fail(apierr.As(err))
		return nil, false
	}
	switch {
	case res.Found:
		return res.Code, true
	case res.Ambiguous:
		cp.reasonViolation(apierr.ReasonAmbiguousValue, at, fmt.Sprintf("%q подходит к нескольким значениям — выберите из candidates или уточните у человека", fmt.Sprint(v)), res.Candidates...)
		if cp.invalid.Details.Candidates == nil {
			cp.invalid.WithCandidates(res.Candidates...)
		}
	default:
		cp.reasonViolation(apierr.ReasonValueNotFound, at, fmt.Sprintf("значения %q нет", fmt.Sprint(v)), res.Candidates...)
		if cp.invalid.Details.Candidates == nil {
			cp.invalid.WithCandidates(res.Candidates...)
		}
	}
	return nil, false
}

func opNames(ops []expr.Op) []string {
	out := make([]string, len(ops))
	for i, o := range ops {
		out[i] = string(o)
	}
	return out
}

// fingerprint — отпечаток того, что определяет набор и порядок записей.
func fingerprint(entity string, r *Request) string {
	b, _ := json.Marshal(struct {
		E string         `json:"e"`
		F map[string]any `json:"f"`
		S []string       `json:"s"`
		I []any          `json:"i"`
	}{entity, r.Filter, r.Sort, r.IDs})
	return hashString(b)
}
