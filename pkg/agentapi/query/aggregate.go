package query

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

type aggGroup struct {
	path   schema.Path
	bucket source.Bucket
	alias  string
}

type aggMetric struct {
	fn    string
	field *schema.Field
	alias string
}

type aggPlan struct {
	groups  []aggGroup
	metrics []aggMetric
	sort    []source.SortKey
	limit   int
}

var metricFuncs = []string{"count", "count_distinct", "sum", "avg", "min", "max"}

func (cp *compiler) aggregate(e *schema.Entity, spec *AggregateSpec, at string) *aggPlan {
	p := &aggPlan{}
	aliases := map[string]bool{}

	for i, g := range spec.GroupBy {
		gat := fmt.Sprintf("%s.group_by[%d]", at, i)
		path, ok := cp.resolveField(e, g.Field, gat)
		if !ok {
			continue
		}
		f := path.Field
		if !f.Groupable {
			var groupable []string
			for _, ff := range path.Last().Fields {
				if ff.Groupable {
					groupable = append(groupable, ff.Name)
				}
			}
			cp.reasonViolation(apierr.ReasonFieldNotGroupable, gat, fmt.Sprintf("по полю %q группировать нельзя", g.Field), groupable...)
			continue
		}
		if cp.visibility(path.Last(), f) != schema.Visible {
			cp.forbidden(g.Field)
			continue
		}
		b := source.Bucket(g.By)
		switch {
		case b == "":
		case f.Type != schema.Date && f.Type != schema.DateTime:
			cp.reasonViolation(apierr.ReasonInvalidValue, gat+".by", "шаг by — только у дат")
			continue
		case !slices.Contains([]source.Bucket{source.Day, source.Week, source.Month, source.Quarter, source.Year}, b):
			cp.reasonViolation(apierr.ReasonInvalidValue, gat+".by", "by — day, week, month, quarter или year")
			continue
		}
		cp.cls = schema.MaxClassification(cp.cls, f.Classification)
		p.groups = append(p.groups, aggGroup{path: path, bucket: b, alias: g.Field})
		aliases[g.Field] = true
	}

	names := make([]string, 0, len(spec.Metrics))
	for k := range spec.Metrics {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, fn := range names {
		v := spec.Metrics[fn]
		mat := at + ".metrics." + fn
		if !slices.Contains(metricFuncs, fn) {
			cp.reasonViolation(apierr.ReasonInvalidOperator, mat, "нет такой метрики", metricFuncs...)
			continue
		}
		if fn == "count" {
			if b, ok := v.(bool); !ok || !b {
				if !ok {
					cp.reasonViolation(apierr.ReasonInvalidValue, mat, "count — true")
				}
				continue
			}
			p.metrics = append(p.metrics, aggMetric{fn: "count", alias: "count"})
			aliases["count"] = true
			continue
		}
		list, ok := v.([]any)
		if !ok {
			cp.reasonViolation(apierr.ReasonInvalidValue, mat, "ожидается массив полей")
			continue
		}
		for j, item := range list {
			fat := fmt.Sprintf("%s[%d]", mat, j)
			name, _ := item.(string)
			f, ok := e.Field(name)
			if !ok {
				cp.reasonViolation(apierr.ReasonUnknownField, fat, fmt.Sprintf("у %s нет поля %q", e.Name, name), schema.Suggest(e.FieldNames(), name, 5)...)
				continue
			}
			if !metricFits(fn, f) {
				cp.reasonViolation(apierr.ReasonInvalidValue, fat, fmt.Sprintf("%s не подходит к полю %q типа %s", fn, name, f.Type))
				continue
			}
			if cp.visibility(e, f) != schema.Visible {
				cp.forbidden(name)
				continue
			}
			cp.cls = schema.MaxClassification(cp.cls, f.Classification)
			alias := fn + "_" + name
			p.metrics = append(p.metrics, aggMetric{fn: fn, field: f, alias: alias})
			aliases[alias] = true
		}
	}
	if len(p.metrics) == 0 && cp.invalid == nil {
		p.metrics = []aggMetric{{fn: "count", alias: "count"}}
		aliases["count"] = true
	}

	sortSpec := spec.Sort
	if len(sortSpec) == 0 {
		if aliases["count"] {
			sortSpec = []string{"-count"}
		} else if len(p.groups) > 0 {
			sortSpec = []string{p.groups[0].alias}
		}
	}
	for i, s := range sortSpec {
		name := strings.TrimPrefix(s, "-")
		if !aliases[name] {
			known := make([]string, 0, len(aliases))
			for a := range aliases {
				known = append(known, a)
			}
			sort.Strings(known)
			cp.reasonViolation(apierr.ReasonFieldNotSortable, fmt.Sprintf("%s.sort[%d]", at, i), fmt.Sprintf("сортировать можно по ключам и метрикам, а не %q", name), known...)
			continue
		}
		p.sort = append(p.sort, source.SortKey{Field: name, Desc: strings.HasPrefix(s, "-")})
	}
	// добор по ключам группировки: порядок групп с равными метриками одинаков в памяти и в базе
	for _, g := range p.groups {
		if !slices.ContainsFunc(p.sort, func(k source.SortKey) bool { return k.Field == g.alias }) {
			p.sort = append(p.sort, source.SortKey{Field: g.alias})
		}
	}

	lim, err := intArg(spec.Limit, cp.lim.DefaultLimit, cp.lim.MaxGroups, at+".limit", 1)
	if err != nil {
		cp.reasonViolation(apierr.ReasonInvalidValue, at+".limit", err.Error())
	}
	p.limit = lim
	return p
}

func metricFits(fn string, f *schema.Field) bool {
	numeric := f.Type == schema.Integer || f.Type == schema.Number
	switch fn {
	case "sum", "avg":
		return numeric
	case "min", "max":
		return numeric || f.Type == schema.Date || f.Type == schema.DateTime
	case "count_distinct":
		return f.Groupable
	}
	return false
}

// --- выполнение ---

func (r *runner) aggregate(e *schema.Entity, p *aggPlan, filter expr.Node) ([]source.Group, int64, error) {
	f := expr.Simplify(filter)
	if expr.IsFalse(f) {
		return nil, 0, nil
	}
	if groups, total, ok, err := r.aggregatePush(e, p, f); ok || err != nil {
		return groups, total, err
	}
	return r.aggregateMemory(e, p, f)
}

func (r *runner) aggregatePush(e *schema.Entity, p *aggPlan, f expr.Node) ([]source.Group, int64, bool, error) {
	ag, ok := e.Source.(source.Aggregator)
	if !ok {
		return nil, 0, false, nil
	}
	req := source.AggregateRequest{Entity: e.Name, Sort: p.sort, Limit: p.limit}
	for _, g := range p.groups {
		if len(g.path.Relations) > 0 || g.path.Field.Computed != nil {
			return nil, 0, false, nil
		}
		req.GroupBy = append(req.GroupBy, source.GroupKey{Field: g.path.Field.Name, Bucket: g.bucket, Alias: g.alias})
	}
	for _, m := range p.metrics {
		sm := source.Metric{Func: m.fn, Alias: m.alias}
		if m.field != nil {
			if m.field.Computed != nil {
				return nil, 0, false, nil
			}
			sm.Field = m.field.Name
		}
		req.Metrics = append(req.Metrics, sm)
	}
	rf, err := r.rewriteRels(e, f)
	if err != nil {
		return nil, 0, false, err
	}
	rf = expr.Simplify(rf)
	if expr.IsFalse(rf) {
		return nil, 0, true, nil
	}
	push, resid := r.split(e, rf)
	if resid != nil {
		return nil, 0, false, nil
	}
	req.Filter = push
	if !ag.CanAggregate(e.Name, req) {
		return nil, 0, false, nil
	}
	if n := r.calls.Add(1); n > int64(r.lim.MaxSourceCalls) {
		return nil, 0, false, r.tooComplex("Слишком много обращений к системе.", "Упростите запрос.", nil)
	}
	groups, total, err := ag.Aggregate(r.ctx, r.c, req)
	if err != nil {
		return nil, 0, false, err
	}
	for _, g := range groups {
		for _, k := range p.groups {
			if k.bucket != "" {
				if t, ok := g[k.alias].(time.Time); ok {
					g[k.alias] = bucketLabel(t, k.bucket)
				}
			}
		}
	}
	return groups, total, true, nil
}

func (r *runner) aggregateMemory(e *schema.Entity, p *aggPlan, f expr.Node) ([]source.Group, int64, error) {
	// какие поля нужны и какие связи «один» подтянуть для путей группировки
	tmp := &node{ent: e}
	var fields []string
	for _, g := range p.groups {
		if len(g.path.Relations) == 0 {
			fields = append(fields, g.path.Field.Name)
			continue
		}
		cur := tmp
		for i, rel := range g.path.Relations {
			fields = append(fields, rel.LocalKey)
			cur = cur.child(rel, g.path.Entities[i+1])
			cur.addField(cur.ent.Key)
		}
		cur.addField(g.path.Field.Name)
	}
	for _, m := range p.metrics {
		if m.field != nil {
			fields = append(fields, m.field.Name)
		}
	}
	recs, err := r.scan(e, f, fields, nil)
	if err != nil {
		return nil, 0, r.scanTooComplex(err,
			fmt.Sprintf("Подсчёт по этим условиям система сама не делает, а записей больше %d.", r.lim.MaxInMemoryRows),
			"Сузьте фильтр (период, организация) или группируйте по полю самой сущности.")
	}
	if err := r.attach(tmp, recs); err != nil {
		return nil, 0, err
	}

	type acc struct {
		key      source.Group
		count    int64
		sums     map[string]float64
		nums     map[string]int64
		mins     map[string]any
		maxs     map[string]any
		distinct map[string]map[string]bool
	}
	buckets := map[string]*acc{}
	var order []string
	for _, rec := range recs {
		key := source.Group{}
		var parts []string
		for _, g := range p.groups {
			v := pathValue(rec, g.path)
			if g.bucket != "" {
				if t, ok := v.(time.Time); ok {
					v = bucketLabel(t, g.bucket)
				}
			}
			key[g.alias] = v
			parts = append(parts, keyString(v))
		}
		ks := strings.Join(parts, "\x00")
		a := buckets[ks]
		if a == nil {
			a = &acc{key: key, sums: map[string]float64{}, nums: map[string]int64{}, mins: map[string]any{},
				maxs: map[string]any{}, distinct: map[string]map[string]bool{}}
			buckets[ks] = a
			order = append(order, ks)
		}
		a.count++
		for _, m := range p.metrics {
			if m.field == nil {
				continue
			}
			v := rec[m.field.Name]
			if v == nil {
				continue
			}
			switch m.fn {
			case "sum", "avg":
				if n, ok := expr.Number(v); ok {
					a.sums[m.alias] += n
					a.nums[m.alias]++
				}
			case "min":
				if cur, ok := a.mins[m.alias]; !ok || compareValues(v, cur, false) < 0 {
					a.mins[m.alias] = v
				}
			case "max":
				if cur, ok := a.maxs[m.alias]; !ok || compareValues(v, cur, false) > 0 {
					a.maxs[m.alias] = v
				}
			case "count_distinct":
				if a.distinct[m.alias] == nil {
					a.distinct[m.alias] = map[string]bool{}
				}
				a.distinct[m.alias][keyString(v)] = true
			}
		}
	}

	groups := make([]source.Group, 0, len(order))
	for _, ks := range order {
		a := buckets[ks]
		g := source.Group{}
		for k, v := range a.key {
			g[k] = v
		}
		for _, m := range p.metrics {
			switch m.fn {
			case "count":
				g[m.alias] = a.count
			case "sum":
				g[m.alias] = a.sums[m.alias]
			case "avg":
				if n := a.nums[m.alias]; n > 0 {
					g[m.alias] = a.sums[m.alias] / float64(n)
				} else {
					g[m.alias] = nil
				}
			case "min":
				g[m.alias] = a.mins[m.alias]
			case "max":
				g[m.alias] = a.maxs[m.alias]
			case "count_distinct":
				g[m.alias] = int64(len(a.distinct[m.alias]))
			}
		}
		groups = append(groups, g)
	}
	slices.SortStableFunc(groups, func(a, b source.Group) int {
		for _, k := range p.sort {
			if c := compareValues(a[k.Field], b[k.Field], k.Desc); c != 0 {
				return c
			}
		}
		return 0
	})
	total := int64(len(groups))
	if len(groups) > p.limit {
		groups = groups[:p.limit]
	}
	return groups, total, nil
}

// pathValue — значение по пути через связи «один» в записи с подтянутыми связями.
func pathValue(rec expr.Record, p schema.Path) any {
	cur := rec
	for _, rel := range p.Relations {
		next, ok := cur[rel.Name].(expr.Record)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur[p.Field.Name]
}

// bucketLabel — подпись шага: 2026-11-03, 2026-W45, 2026-11, 2026-Q4, 2026.
func bucketLabel(t time.Time, b source.Bucket) string {
	switch b {
	case source.Day:
		return t.Format("2006-01-02")
	case source.Week:
		y, w := t.ISOWeek()
		return fmt.Sprintf("%d-W%02d", y, w)
	case source.Month:
		return t.Format("2006-01")
	case source.Quarter:
		return fmt.Sprintf("%d-Q%d", t.Year(), (int(t.Month())-1)/3+1)
	}
	return t.Format("2006")
}
