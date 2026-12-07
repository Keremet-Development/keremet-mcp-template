package query

import (
	"context"
	"crypto/rand"
	"fmt"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
	"slices"
	"sort"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

// Engine выполняет запросы к сущностям реестра.
type Engine struct {
	Registry *schema.Registry
	// Secret — ключ подписи курсоров. Пусто — случайный на процесс (курсор не переживёт перезапуск
	// и не подойдёт другой копии сервера: задайте общий в настройках).
	Secret []byte
	// Location — часовой пояс относительных дат (today, -7d). nil — Asia/Bishkek.
	Location *time.Location
	// Now — часы (для тестов).
	Now func() time.Time
	// Texts — переводы текстов сущностей (Title, Description, вопросы примеров, описания связей) на ky и en.
	Texts i18n.Catalog
}

// NewEngine — движок над реестром. Реестр проверяется сразу.
func NewEngine(reg *schema.Registry, secret []byte) (*Engine, error) {
	if err := reg.Validate(); err != nil {
		return nil, err
	}
	if len(secret) == 0 {
		secret = make([]byte, 32)
		_, _ = rand.Read(secret)
	}
	loc, err := time.LoadLocation("Asia/Bishkek")
	if err != nil {
		loc = time.FixedZone("Asia/Bishkek", 6*3600)
	}
	return &Engine{Registry: reg, Secret: secret, Location: loc, Now: time.Now}, nil
}

// Stats — для журнала и метрик: форма запроса без значений.
type Stats struct {
	Entity      string
	Fields      []string
	FilterKeys  []string
	Expand      []string
	Aggregate   bool
	SourceCalls int64
	Rows        int64
	Truncated   bool
}

// Result — ответ инструмента.
type Result struct {
	Body           map[string]any
	Classification schema.Classification
	Stats          Stats
}

// Query выполняет запрос к сущности. raw — аргументы инструмента (JSON).
func (e *Engine) Query(ctx context.Context, c caller.Caller, entity string, raw []byte) (*Result, error) {
	ent, ok := e.Registry.Entity(entity)
	if !ok {
		return nil, apierr.Newf(apierr.NotFound, apierr.ReasonUnknownField, "Нет сущности %q.", entity)
	}
	lim := e.Registry.LimitsOf(ent)
	if lim.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lim.Timeout)
		defer cancel()
	}
	req, err := ParseRequest(raw)
	if err != nil {
		return nil, err
	}
	now := e.Now()
	if e.Location != nil {
		now = now.In(e.Location)
	}
	cp := &compiler{ctx: ctx, c: c, reg: e.Registry, lim: lim, now: now,
		vis: map[visKey]schema.Visibility{}, access: map[string]bool{}, scopes: map[string]expr.Node{},
		filterKeys: map[string]bool{}}
	if !cp.requireAccess(ent, "") {
		return nil, cp.err()
	}

	// общее для списка и подсчётов: фильтр, ids, права
	filter := cp.filter(ent, req.Filter, "filter")
	if len(req.IDs) > 0 {
		if len(req.IDs) > lim.MaxIDs {
			cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
				fmt.Sprintf("ids: не больше %d за раз.", lim.MaxIDs)).WithRetry(false, 0).
				WithLimits(map[string]any{"max_ids": lim.MaxIDs}))
		}
		keyField, _ := ent.Field(ent.Key)
		var ids []any
		for i, id := range req.IDs {
			v, ok := cp.scalar(ent, keyField, id, fmt.Sprintf("ids[%d]", i))
			if ok {
				ids = append(ids, v)
			}
		}
		filter = expr.Conj(filter, expr.Cmp{Field: ent.Key, Op: expr.In, Value: ids})
	}

	stats := Stats{Entity: ent.Name}
	r := &runner{ctx: ctx, c: c, reg: e.Registry, cp: cp, lim: lim}
	sh := &shaper{ctx: ctx, cp: cp, lang: e.Registry.Language}

	if req.Aggregate != nil {
		if len(req.Fields) > 0 || len(req.Expand) > 0 || req.Cursor != "" || req.Sort != nil || req.Limit != nil {
			cp.violation("aggregate", "с aggregate нельзя fields, expand, sort, limit и cursor: у aggregate свои sort и limit")
		}
		p := cp.aggregate(ent, req.Aggregate, "aggregate")
		if err := cp.err(); err != nil {
			return nil, err
		}
		groups, total, err := r.aggregate(ent, p, expr.Conj(filter, cp.scope(ent)))
		if err != nil {
			return nil, apierr.As(err)
		}
		body := sh.groupsBody(ent, p, groups, total)
		body["notes"] = append(append([]string{}, cp.notes...), body["notes"].([]string)...)
		stats.Aggregate, stats.FilterKeys = true, keysOf(cp.filterKeys)
		stats.SourceCalls, stats.Rows = r.calls.Load(), r.rows.Load()
		stats.Truncated = body["truncated"].(bool)
		return &Result{Body: body, Classification: cp.cls, Stats: stats}, nil
	}

	root := &node{ent: ent}
	cp.selection(root, req.Fields, "fields", 0)
	if req.Expand != nil {
		cp.expand(root, req.Expand, "expand", 0)
	}
	root.sort = cp.sortKeys(ent, req.Sort, "sort")
	limit, lerr := intArg(req.Limit, lim.DefaultLimit, lim.MaxLimit, "limit", 0)
	if lerr != nil {
		cp.reasonViolation(apierr.ReasonInvalidValue, "limit", lerr.Error())
	}
	if est := estimateRows(root, limit); est > lim.MaxRows {
		cp.fail(apierr.New(apierr.ResourceExhausted, apierr.ReasonQueryTooComplex,
			fmt.Sprintf("Запрос может вернуть до %d записей (limit × limit в expand), можно не больше %d.", est, lim.MaxRows)).
			WithRetry(false, 0).WithHint("Уменьшите limit или limit в expand.").
			WithLimits(map[string]any{"max_rows": lim.MaxRows, "estimated_rows": est}))
	}
	fp := fingerprint(ent.Name, req)
	var cur *cursorState
	if req.Cursor != "" {
		c, err := decodeCursor(e.Secret, req.Cursor, fp)
		if err != nil {
			return nil, err
		}
		cur = c
	}
	if err := cp.err(); err != nil {
		return nil, err
	}

	res, err := r.page(ent, expr.Conj(filter, cp.scope(ent)), r.needFields(root), root.sort, limit, cur)
	if err != nil {
		return nil, apierr.As(err)
	}
	if err := r.attach(root, res.recs); err != nil {
		return nil, apierr.As(err)
	}
	// курсор после count показанных записей: весь ответ — курсор страницы; урезанный бюджетом — с места обрыва
	cursorFor := func(count int) string {
		var next cursorState
		switch {
		case count == len(res.recs) && res.next != nil:
			next = *res.next
		case res.next != nil && res.next.After == nil:
			off := 0
			if cur != nil {
				off = cur.Offset
			}
			next = cursorState{Offset: off + count}
		default:
			next = cursorState{After: afterValues(sortValues(res.recs[count-1], root.sort))}
		}
		next.Query = fp
		return encodeCursor(e.Secret, next)
	}
	body, truncated, err := sh.listBody(root, res, lim.ResponseBudget, cursorFor, cp.notes)
	if err != nil {
		return nil, err
	}

	stats.Fields = slices.Clone(root.fields)
	stats.FilterKeys = keysOf(cp.filterKeys)
	stats.Expand = slices.Clone(root.order)
	stats.SourceCalls, stats.Rows, stats.Truncated = r.calls.Load(), r.rows.Load(), truncated
	return &Result{Body: body, Classification: cp.cls, Stats: stats}, nil
}

func estimateRows(n *node, limit int) int {
	total := limit
	for _, name := range n.order {
		child := n.children[name]
		per := 1
		if child.rel.Cardinality == schema.Many {
			per = max(child.limit, 1)
		}
		total += limit * estimateRows(child, per)
	}
	return total
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CanQuery — виден ли инструмент сущности этому вызывающему (для tools/list).
func (e *Engine) CanQuery(ctx context.Context, c caller.Caller, entity string) bool {
	ent, ok := e.Registry.Entity(entity)
	if !ok {
		return false
	}
	cp := &compiler{ctx: ctx, c: c, reg: e.Registry, access: map[string]bool{}}
	return cp.canQuery(ent) && cp.err() == nil
}
