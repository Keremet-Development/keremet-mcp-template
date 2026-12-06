package query

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// shaper превращает записи в ответ: вложенные объекты по путям, маски, названия справочников, даты.
type shaper struct {
	ctx  context.Context
	cp   *compiler
	lang string
}

func (s *shaper) value(e *schema.Entity, f *schema.Field, v any) any {
	if v == nil {
		return nil
	}
	if s.cp.visibility(e, f) == schema.Masked {
		if f.Mask != nil {
			return f.Mask(v)
		}
		return "***"
	}
	if f.Type == schema.Enum && f.Dictionary != nil {
		return schema.LabelOf(s.ctx, f.Dictionary, v, s.lang)
	}
	return outValue(f.Type, v)
}

// render — запись уровня n; nestedCap — сколько записей связей «много» показывать (-1 — все).
func (s *shaper) render(n *node, rec expr.Record, nestedCap int) map[string]any {
	out := make(map[string]any, len(n.fields)+len(n.order))
	for _, name := range n.fields {
		f, ok := n.ent.Field(name)
		if !ok {
			continue
		}
		// второй рубеж: скрытое поле не уходит, даже если источник его вернул
		if s.cp.visibility(n.ent, f) == schema.Hidden {
			continue
		}
		out[name] = s.value(n.ent, f, rec[name])
	}
	for _, name := range n.order {
		child := n.children[name]
		switch v := rec[name].(type) {
		case expr.Record:
			out[name] = s.render(child, v, nestedCap)
		case *many:
			items := v.items
			truncated := v.truncated
			if nestedCap >= 0 && len(items) > nestedCap {
				items, truncated = items[:nestedCap], true
			}
			list := make([]map[string]any, len(items))
			for i, it := range items {
				list[i] = s.render(child, it, nestedCap)
			}
			m := map[string]any{"items": list, "truncated": truncated}
			if v.total != nil {
				m["total"] = *v.total
			} else {
				m["total"] = nil
			}
			out[name] = m
		default:
			out[name] = nil
		}
	}
	return out
}

func size(v any) int {
	b, _ := json.Marshal(v)
	return utf8.RuneCount(b)
}

func maxNested(n *node, recs []expr.Record) int {
	best := 0
	for _, rec := range recs {
		for _, name := range n.order {
			child := n.children[name]
			switch v := rec[name].(type) {
			case *many:
				best = max(best, len(v.items), maxNested(child, v.items))
			case expr.Record:
				best = max(best, maxNested(child, []expr.Record{v}))
			}
		}
	}
	return best
}

// listBody — ответ со списком в бюджете символов: сначала урезаются вложенные списки, потом верхний.
func (s *shaper) listBody(root *node, res pageResult, budget int, cursorFor func(count int) string, notes []string) (map[string]any, bool, error) {
	build := func(nestedCap, count int, extra ...string) map[string]any {
		items := make([]map[string]any, 0, count)
		for _, rec := range res.recs[:count] {
			items = append(items, s.render(root, rec, nestedCap))
		}
		body := map[string]any{"items": items, "returned": count}
		if res.total != nil {
			body["total"] = *res.total
		} else {
			body["total"] = nil
		}
		truncated := res.more || count < len(res.recs)
		body["truncated"] = truncated
		if truncated && count > 0 {
			body["next_cursor"] = cursorFor(count)
		}
		n := append([]string{}, notes...)
		switch {
		case count == 0 && len(res.recs) == 0:
			n = append(n, "Ничего не найдено. Ослабьте фильтр или проверьте значения.")
		case truncated:
			total := "?"
			if res.total != nil {
				total = fmt.Sprint(*res.total)
			}
			n = append(n, fmt.Sprintf("Показано %d из %s. Для подсчётов используйте aggregate, для продолжения — cursor.", count, total))
		}
		body["notes"] = append(n, extra...)
		return body
	}

	all := len(res.recs)
	full := build(-1, all)
	if size(full) <= budget {
		return full, res.more, nil
	}
	// 1. вложенные списки
	hi := maxNested(root, res.recs)
	const nestedNote = "Вложенные списки урезаны до бюджета ответа: total у них полный."
	for c := hi - 1; c >= 0; c-- {
		if b := build(c, all, nestedNote); size(b) <= budget {
			return b, true, nil
		}
	}
	// 2. верхний список (без вложенных записей) — двоичным поиском
	const topNote = "Ответ урезан до бюджета: выберите меньше полей, чтобы получить больше записей за раз."
	lo, best := 1, 0
	hiN := all
	for lo <= hiN {
		mid := (lo + hiN) / 2
		if size(build(0, mid, topNote)) <= budget {
			best, lo = mid, mid+1
		} else {
			hiN = mid - 1
		}
	}
	if best == 0 {
		return nil, false, apierr.New(apierr.ResourceExhausted, apierr.ReasonResultTooLarge,
			"Даже одна запись не помещается в ответ.").WithRetry(false, 0).
			WithHint("Выберите меньше полей (fields) или уберите expand.")
	}
	return build(0, best, topNote), true, nil
}

func (s *shaper) groupsBody(e *schema.Entity, p *aggPlan, groups []source.Group, total int64) map[string]any {
	out := make([]map[string]any, len(groups))
	for i, g := range groups {
		key := map[string]any{}
		for _, k := range p.groups {
			v := g[k.alias]
			if k.bucket == "" {
				v = s.value(k.path.Last(), k.path.Field, v)
			}
			key[k.alias] = v
		}
		item := map[string]any{"key": key}
		for _, m := range p.metrics {
			v := g[m.alias]
			if m.field != nil && (m.fn == "min" || m.fn == "max") {
				v = outValue(m.field.Type, v)
			}
			item[m.alias] = v
		}
		out[i] = item
	}
	notes := []string{}
	if len(groups) == 0 {
		notes = append(notes, "Ничего не найдено. Ослабьте фильтр.")
	}
	truncated := total > int64(len(groups))
	if truncated {
		notes = append(notes, fmt.Sprintf("Показано %d групп из %d: увеличьте aggregate.limit или сузьте фильтр.", len(groups), total))
	}
	_ = e
	return map[string]any{"groups": out, "total_groups": total, "truncated": truncated, "notes": notes}
}
