package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// errScanLimit — записей больше, чем движок готов обработать в памяти.
var errScanLimit = errors.New("query: превышен лимит записей в памяти")

// errNoPaging — источник отдал полную страницу, но листать дальше не умеет.
// Оборачивает errScanLimit: для отката «по странице на родителя» это тот же случай.
var errNoPaging = fmt.Errorf("%w: источник не листает", errScanLimit)

const defaultPageSize = 500

// runner выполняет проверенный запрос.
type runner struct {
	ctx context.Context
	c   caller.Caller
	reg *schema.Registry
	cp  *compiler
	lim schema.Limits

	calls atomic.Int64
	rows  atomic.Int64
}

// scanTooComplex — понятная ошибка, если выборка в память не удалась: msg — про лимит записей.
func (r *runner) scanTooComplex(err error, msg, hint string) error {
	switch {
	case errors.Is(err, errNoPaging):
		return r.tooComplex("Система не умеет этот фильтр или сортировку сама и не отдаёт записи постранично, а первая страница полная.",
			hint, map[string]any{"max_in_memory_rows": r.lim.MaxInMemoryRows})
	case errors.Is(err, errScanLimit):
		return r.tooComplex(msg, hint, map[string]any{"max_in_memory_rows": r.lim.MaxInMemoryRows})
	}
	return err
}

func (r *runner) tooComplex(msg, hint string, limits map[string]any) *apierr.Error {
	return apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex, msg).
		WithRetry(false, 0).WithHint(hint).WithLimits(limits)
}

func (r *runner) fetch(e *schema.Entity, req source.Request) (source.Page, error) {
	if n := r.calls.Add(1); n > int64(r.lim.MaxSourceCalls) {
		return source.Page{}, r.tooComplex(
			fmt.Sprintf("Запрос требует больше %d обращений к системе.", r.lim.MaxSourceCalls),
			"Сузьте фильтр, уменьшите limit или expand.", map[string]any{"max_source_calls": r.lim.MaxSourceCalls})
	}
	req.Entity = e.Name
	page, err := e.Source.Fetch(r.ctx, r.c, req)
	if err != nil {
		return source.Page{}, err
	}
	r.rows.Add(int64(len(page.Records)))
	return page, nil
}

// --- какие поля просить у источника ---

func storageFields(e *schema.Entity, wanted ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	var add func(name string)
	add = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		f, ok := e.Field(name)
		if !ok {
			return
		}
		if f.Computed != nil {
			for _, d := range f.Computed.DependsOn {
				add(d)
			}
			return
		}
		out = append(out, name)
	}
	add(e.Key)
	for _, list := range wanted {
		for _, w := range list {
			add(w)
		}
	}
	return out
}

func sortFields(keys []source.SortKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Field
	}
	return out
}

func computedIn(e *schema.Entity, fields []string) bool {
	for _, name := range fields {
		if f, ok := e.Field(name); ok && f.Computed != nil {
			return true
		}
	}
	return false
}

func compute(e *schema.Entity, recs []expr.Record) {
	for i := range e.Fields {
		f := &e.Fields[i]
		if f.Computed == nil {
			continue
		}
		for _, rec := range recs {
			ready := true
			for _, d := range f.Computed.DependsOn {
				if _, ok := rec[d]; !ok {
					ready = false
					break
				}
			}
			if ready {
				rec[f.Name] = f.Computed.Fn(rec)
			}
		}
	}
}

// --- что источник выполнит сам ---

func (r *runner) pushable(e *schema.Entity, caps source.Capabilities, n expr.Node) bool {
	switch v := n.(type) {
	case nil:
		return true
	case expr.Cmp:
		if f, ok := e.Field(v.Field); !ok || f.Computed != nil {
			return false
		}
		if !caps.SupportsOp(v.Field, v.Op) {
			return false
		}
		if list, ok := v.Value.([]any); ok && caps.MaxInList > 0 && len(list) > caps.MaxInList && (v.Op == expr.In || v.Op == expr.Nin) {
			return false
		}
		return true
	case expr.And:
		for _, c := range v {
			if !r.pushable(e, caps, c) {
				return false
			}
		}
		return true
	case expr.Or:
		if !caps.Logic {
			return false
		}
		for _, c := range v {
			if !r.pushable(e, caps, c) {
				return false
			}
		}
		return true
	case expr.Not:
		return caps.Logic && r.pushable(e, caps, v.Node)
	case expr.Rel:
		if !caps.RelationFilters || !sameSource(v.TargetSource, e.Source) {
			return false
		}
		target, ok := r.reg.Entity(v.Target)
		if !ok {
			return false
		}
		return r.pushable(target, target.Source.Capabilities(target.Name), v.Filter)
	}
	return false
}

func (r *runner) split(e *schema.Entity, n expr.Node) (push, resid expr.Node) {
	caps := e.Source.Capabilities(e.Name)
	var p, rs []expr.Node
	for _, c := range expr.Conjuncts(n) {
		if r.pushable(e, caps, c) {
			p = append(p, c)
		} else {
			rs = append(rs, c)
		}
	}
	return expr.Conj(p...), expr.Conj(rs...)
}

// --- фильтры через связи ---

// rewriteRels заменяет фильтры через связи, которые источник не выполнит сам, списками ключей:
// any → ключ in (…), none → not in (…), count → по числу связанных. Права цели уже внутри Rel.Filter.
func (r *runner) rewriteRels(e *schema.Entity, n expr.Node) (expr.Node, error) {
	switch v := n.(type) {
	case expr.And:
		out := make(expr.And, 0, len(v))
		for _, c := range v {
			rc, err := r.rewriteRels(e, c)
			if err != nil {
				return nil, err
			}
			out = append(out, rc)
		}
		return out, nil
	case expr.Or:
		out := make(expr.Or, 0, len(v))
		for _, c := range v {
			rc, err := r.rewriteRels(e, c)
			if err != nil {
				return nil, err
			}
			out = append(out, rc)
		}
		return out, nil
	case expr.Not:
		inner, err := r.rewriteRels(e, v.Node)
		if err != nil {
			return nil, err
		}
		return expr.Not{Node: inner}, nil
	case expr.Rel:
		if r.pushable(e, e.Source.Capabilities(e.Name), v) {
			return v, nil
		}
		return r.semiJoin(v)
	}
	return n, nil
}

func (r *runner) semiJoin(rel expr.Rel) (expr.Node, error) {
	target, ok := r.reg.Entity(rel.Target)
	if !ok {
		return nil, fmt.Errorf("query: нет сущности %q", rel.Target)
	}
	recs, err := r.scan(target, rel.Filter, []string{rel.TargetKey}, nil)
	if err != nil {
		return nil, r.scanTooComplex(err,
			fmt.Sprintf("Условие по связи %q подходит к слишком многим записям (больше %d).", rel.Relation, r.lim.MaxInMemoryRows),
			"Уточните условие внутри связи или добавьте другие фильтры.")
	}
	counts := map[string]int64{}
	values := map[string]any{}
	var order []string
	for _, rec := range recs {
		k := rec[rel.TargetKey]
		if k == nil {
			continue
		}
		ks := keyString(k)
		if _, seen := values[ks]; !seen {
			order = append(order, ks)
			values[ks] = k
		}
		counts[ks]++
	}
	in := func(keys []string) expr.Node {
		if len(keys) == 0 {
			return expr.Const(false)
		}
		list := make([]any, len(keys))
		for i, k := range keys {
			list[i] = values[k]
		}
		return expr.Cmp{Field: rel.LocalKey, Op: expr.In, Value: list}
	}
	switch rel.Quant {
	case expr.Any:
		return in(order), nil
	case expr.None:
		return expr.Simplify(expr.Not{Node: in(order)}), nil
	}
	// count: если подходит и ноль, то «не входит в ключи, где число не подходит»
	var pass, fail []string
	for _, k := range order {
		if cmpInt(counts[k], rel.CountOp, rel.CountValue) {
			pass = append(pass, k)
		} else {
			fail = append(fail, k)
		}
	}
	if cmpInt(0, rel.CountOp, rel.CountValue) {
		return expr.Simplify(expr.Not{Node: in(fail)}), nil
	}
	return in(pass), nil
}

func cmpInt(a int64, op expr.Op, b int64) bool {
	switch op {
	case expr.Eq:
		return a == b
	case expr.Ne:
		return a != b
	case expr.Gt:
		return a > b
	case expr.Gte:
		return a >= b
	case expr.Lt:
		return a < b
	case expr.Lte:
		return a <= b
	}
	return false
}

func keyString(v any) string {
	if f, ok := expr.Number(v); ok && f == float64(int64(f)) {
		return fmt.Sprintf("n:%d", int64(f))
	}
	return fmt.Sprintf("%T:%v", v, v)
}

// --- выборка всего подходящего (для связей, подсчётов и запросов, которые источник не выполнит сам) ---

func (r *runner) scan(e *schema.Entity, filter expr.Node, fields []string, sortKeys []source.SortKey) ([]expr.Record, error) {
	f := expr.Simplify(filter)
	if expr.IsFalse(f) {
		return nil, nil
	}
	f, err := r.rewriteRels(e, f)
	if err != nil {
		return nil, err
	}
	f = expr.Simplify(f)
	if expr.IsFalse(f) {
		return nil, nil
	}
	push, resid := r.split(e, f)
	caps := e.Source.Capabilities(e.Name)
	need := storageFields(e, fields, expr.Fields(resid), sortFields(sortKeys))

	sortPush := len(sortKeys) > 0 && caps.SupportsSort(sortKeys) && !computedIn(e, sortFields(sortKeys))
	pageSort := sortKeys
	if !sortPush {
		pageSort = []source.SortKey{{Field: e.Key}}
		if !caps.SupportsSort(pageSort) {
			pageSort = nil
		}
	}
	size := defaultPageSize
	if caps.MaxLimit > 0 && caps.MaxLimit < size {
		size = caps.MaxLimit
	}
	size = min(size, r.lim.MaxInMemoryRows+1)

	var all []expr.Record
	req := source.Request{Filter: push, Fields: need, Sort: pageSort, Limit: size}
	for {
		page, err := r.fetch(e, req)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Records...)
		if len(all) > r.lim.MaxInMemoryRows {
			return nil, errScanLimit
		}
		full := len(page.Records) >= size || page.More
		if !full || len(page.Records) == 0 {
			break
		}
		switch {
		case caps.Keyset && pageSort != nil:
			req.After = sortValues(page.Records[len(page.Records)-1], pageSort)
		case caps.Offset:
			req.Offset += len(page.Records)
		default:
			// источник не листает, а страница полная — дальше записей не получить
			return nil, errNoPaging
		}
	}

	compute(e, all)
	if resid != nil {
		kept := all[:0]
		for _, rec := range all {
			ok, err := expr.Match(resid, rec)
			if err != nil {
				return nil, err
			}
			if ok {
				kept = append(kept, rec)
			}
		}
		all = kept
	}
	if len(sortKeys) > 0 && !sortPush {
		sortRecords(all, sortKeys)
	}
	return all, nil
}

// --- страница верхнего уровня ---

type pageResult struct {
	recs  []expr.Record
	total *int64
	more  bool
	// next — курсор следующей страницы без отпечатка (его добавит engine).
	next *cursorState
}

func (r *runner) page(e *schema.Entity, filter expr.Node, fields []string, sortKeys []source.SortKey, limit int, cur *cursorState) (pageResult, error) {
	zero := int64(0)
	f := expr.Simplify(filter)
	if expr.IsFalse(f) {
		return pageResult{total: &zero}, nil
	}
	f, err := r.rewriteRels(e, f)
	if err != nil {
		return pageResult{}, err
	}
	f = expr.Simplify(f)
	if expr.IsFalse(f) {
		return pageResult{total: &zero}, nil
	}
	push, resid := r.split(e, f)
	caps := e.Source.Capabilities(e.Name)
	need := storageFields(e, fields, sortFields(sortKeys))
	sortPush := caps.SupportsSort(sortKeys) && !computedIn(e, sortFields(sortKeys))

	var after []any
	if cur != nil && cur.After != nil {
		if after, err = cur.after(); err != nil {
			return pageResult{}, apierr.New(apierr.InvalidArgument, apierr.ReasonCursorInvalid, "Курсор испорчен.").WithHint("Начните без cursor.")
		}
	}
	direct := resid == nil && sortPush &&
		(cur == nil || (after != nil && caps.Keyset) || (after == nil && caps.Offset))

	if direct {
		req := source.Request{Filter: push, Fields: need, Sort: sortKeys, Limit: limit + 1, WithTotal: caps.Total, After: after}
		if cur != nil && after == nil {
			req.Offset = cur.Offset
		}
		if caps.MaxLimit > 0 && req.Limit > caps.MaxLimit {
			req.Limit = caps.MaxLimit
		}
		if limit == 0 {
			req.Limit = 0
		}
		page, err := r.fetch(e, req)
		if err != nil {
			return pageResult{}, err
		}
		recs := page.Records
		more := page.More || len(recs) > limit
		if len(recs) > limit {
			recs = recs[:limit]
		}
		compute(e, recs)
		res := pageResult{recs: recs, total: page.Total, more: more}
		if more && len(recs) > 0 {
			res.next = r.nextCursor(caps, recs, sortKeys, cur)
		}
		return res, nil
	}

	all, err := r.scan(e, f, need, sortKeys)
	if err != nil {
		return pageResult{}, r.scanTooComplex(err,
			fmt.Sprintf("Система не умеет этот фильтр или сортировку сама, а записей больше %d.", r.lim.MaxInMemoryRows),
			"Добавьте фильтр по другим полям, чтобы записей стало меньше, или уберите сортировку по вычисляемому полю.")
	}
	total := int64(len(all))
	start := 0
	switch {
	case after != nil:
		start = len(all)
		for i, rec := range all {
			if compareTuple(sortValues(rec, sortKeys), after, sortKeys) > 0 {
				start = i
				break
			}
		}
	case cur != nil:
		start = min(cur.Offset, len(all))
	}
	end := min(start+limit, len(all))
	recs := all[start:end]
	res := pageResult{recs: recs, total: &total, more: end < len(all)}
	if res.more && len(recs) > 0 {
		res.next = &cursorState{After: afterValues(sortValues(recs[len(recs)-1], sortKeys))}
	}
	return res, nil
}

func (r *runner) nextCursor(caps source.Capabilities, recs []expr.Record, sortKeys []source.SortKey, cur *cursorState) *cursorState {
	if !caps.Keyset && caps.Offset {
		off := 0
		if cur != nil {
			off = cur.Offset
		}
		return &cursorState{Offset: off + len(recs)}
	}
	return &cursorState{After: afterValues(sortValues(recs[len(recs)-1], sortKeys))}
}

// --- вложенные связи ---

// many — значение связи «много» в записи.
type many struct {
	items     []expr.Record
	total     *int64
	truncated bool
}

func (r *runner) needFields(n *node) []string {
	out := slices.Clone(n.fields)
	for _, name := range n.order {
		out = append(out, n.children[name].rel.LocalKey)
	}
	return out
}

func (r *runner) attach(n *node, recs []expr.Record) error {
	if len(recs) == 0 {
		return nil
	}
	for _, name := range n.order {
		child := n.children[name]
		var err error
		if child.rel.Cardinality == schema.One {
			err = r.attachOne(child, recs)
		} else {
			err = r.attachMany(child, recs)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func distinctKeys(recs []expr.Record, field string) []any {
	seen := map[string]bool{}
	var out []any
	for _, rec := range recs {
		v := rec[field]
		if v == nil {
			continue
		}
		k := keyString(v)
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

func (r *runner) inLimit(e *schema.Entity) int {
	n := r.lim.MaxInList
	if c := e.Source.Capabilities(e.Name).MaxInList; c > 0 && c < n {
		n = c
	}
	return max(n, 1)
}

// byKeys — записи цели, где field in keys (пакетами), с правами цели.
func (r *runner) byKeys(target *schema.Entity, field string, keys []any, extra expr.Node, fields []string, sortKeys []source.SortKey) ([]expr.Record, error) {
	var out []expr.Record
	scope := r.cp.scope(target)
	for chunk := range slices.Chunk(keys, r.inLimit(target)) {
		f := expr.Conj(expr.Cmp{Field: field, Op: expr.In, Value: chunk}, extra, scope)
		recs, err := r.scan(target, f, append(slices.Clone(fields), field), sortKeys)
		if err != nil {
			return nil, err
		}
		out = append(out, recs...)
	}
	if len(sortKeys) > 0 {
		sortRecords(out, sortKeys)
	}
	return out, nil
}

func (r *runner) attachOne(child *node, recs []expr.Record) error {
	rel, target := child.rel, child.ent
	keys := distinctKeys(recs, rel.LocalKey)
	got, err := r.byKeys(target, rel.TargetKey, keys, nil, r.needFields(child), nil)
	if err != nil {
		return err
	}
	idx := map[string]expr.Record{}
	for _, g := range got {
		idx[keyString(g[rel.TargetKey])] = g
	}
	for _, rec := range recs {
		if k := rec[rel.LocalKey]; k != nil {
			if g, ok := idx[keyString(k)]; ok {
				rec[rel.Name] = g
				continue
			}
		}
		rec[rel.Name] = nil
	}
	return r.attach(child, got)
}

func (r *runner) attachMany(child *node, recs []expr.Record) error {
	rel, target := child.rel, child.ent
	keys := distinctKeys(recs, rel.LocalKey)
	groups := map[string]*many{}
	var included []expr.Record

	if child.limit == 0 {
		got, err := r.byKeys(target, rel.TargetKey, keys, child.filter, nil, nil)
		if err != nil {
			return r.manyErr(rel, err)
		}
		for _, g := range got {
			k := keyString(g[rel.TargetKey])
			if groups[k] == nil {
				groups[k] = &many{total: new(int64)}
			}
			*groups[k].total++
			groups[k].truncated = true // limit 0: записей нет, есть только total
		}
	} else {
		got, err := r.byKeys(target, rel.TargetKey, keys, child.filter, r.needFields(child), child.sort)
		switch {
		case errors.Is(err, errScanLimit):
			// связанных записей слишком много, чтобы взять все: по странице на каждого родителя
			if groups, err = r.perParent(child, keys); err != nil {
				return r.manyErr(rel, err)
			}
		case err != nil:
			return r.manyErr(rel, err)
		default:
			for _, g := range got {
				k := keyString(g[rel.TargetKey])
				m := groups[k]
				if m == nil {
					m = &many{total: new(int64)}
					groups[k] = m
				}
				*m.total++
				if len(m.items) < child.limit {
					m.items = append(m.items, g)
				} else {
					m.truncated = true
				}
			}
		}
		for _, m := range groups {
			included = append(included, m.items...)
		}
	}

	for _, rec := range recs {
		k := rec[rel.LocalKey]
		var m *many
		if k != nil {
			m = groups[keyString(k)]
		}
		if m == nil {
			zero := int64(0)
			m = &many{total: &zero}
		}
		rec[rel.Name] = m
	}
	return r.attach(child, included)
}

func (r *runner) manyErr(rel *schema.Relation, err error) error {
	return r.scanTooComplex(err,
		fmt.Sprintf("Связанных записей «%s» слишком много.", rel.Name),
		"Уменьшите limit верхнего уровня или добавьте filter в expand.")
}

func (r *runner) perParent(child *node, keys []any) (map[string]*many, error) {
	rel, target := child.rel, child.ent
	conc := target.Source.Capabilities(target.Name).MaxConcurrency
	if conc <= 0 {
		conc = 4
	}
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		sem     = make(chan struct{}, conc)
		groups  = map[string]*many{}
		firstEr error
	)
	scope := r.cp.scope(target)
	for _, k := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			f := expr.Conj(expr.Cmp{Field: rel.TargetKey, Op: expr.Eq, Value: k}, child.filter, scope)
			res, err := r.page(target, f, append(r.needFields(child), rel.TargetKey), child.sort, child.limit, nil)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstEr == nil {
					firstEr = err
				}
				return
			}
			groups[keyString(k)] = &many{items: res.recs, total: res.total, truncated: res.more}
		}()
	}
	wg.Wait()
	return groups, firstEr
}

// --- сортировка в памяти ---

func sortValues(rec expr.Record, keys []source.SortKey) []any {
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = rec[k.Field]
	}
	return out
}

// compareValues — порядок с NULL в конце (при любом направлении).
func compareValues(a, b any, desc bool) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	c, ok := expr.Compare(a, b)
	if !ok {
		c = compareStrings(fmt.Sprint(a), fmt.Sprint(b))
	}
	if desc {
		return -c
	}
	return c
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareTuple(a, b []any, keys []source.SortKey) int {
	for i, k := range keys {
		if i >= len(a) || i >= len(b) {
			break
		}
		if c := compareValues(a[i], b[i], k.Desc); c != 0 {
			return c
		}
	}
	return 0
}

func sortRecords(recs []expr.Record, keys []source.SortKey) {
	slices.SortStableFunc(recs, func(a, b expr.Record) int {
		return compareTuple(sortValues(a, keys), sortValues(b, keys), keys)
	})
}

// sameSource — один ли это источник (соединения внутри одной базы). Несравнимые значения — разные.
func sameSource(a, b any) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func errorsIs(err, target error) bool { return errors.Is(err, target) }
