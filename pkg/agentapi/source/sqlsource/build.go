package sqlsource

import (
	"fmt"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// builder собирает один запрос: текст и параметры.
//
// Логика двузначная, как в expr.Match: сравнение с NULL — ложь, ne/nin с NULL — истина. Поэтому NOT над
// любым условием даёт то же, что в памяти (в SQL NOT (NULL) было бы NULL и запись бы пропала).
type builder struct {
	s     *Source
	args  []any
	alias int
}

func (b *builder) param(v any) string {
	b.args = append(b.args, v)
	return b.s.dialect.Placeholder(len(b.args))
}

func (b *builder) nextAlias() string {
	a := fmt.Sprintf("t%d", b.alias)
	b.alias++
	return a
}

func (b *builder) col(t *table, alias, field string) (string, error) {
	c, ok := t.column(field)
	if !ok {
		return "", fmt.Errorf("sqlsource: у %s нет столбца для поля %q", t.entity.Name, field)
	}
	return alias + "." + b.s.dialect.Quote(c), nil
}

// where — условие над записями таблицы t под именем alias. nil — "1=1".
func (b *builder) where(t *table, alias string, n expr.Node) (string, error) {
	switch v := n.(type) {
	case nil:
		return "1=1", nil
	case expr.Const:
		if v {
			return "1=1", nil
		}
		return "1=0", nil
	case expr.And:
		return b.join(t, alias, []expr.Node(v), " AND ", "1=1")
	case expr.Or:
		return b.join(t, alias, []expr.Node(v), " OR ", "1=0")
	case expr.Not:
		s, err := b.where(t, alias, v.Node)
		if err != nil {
			return "", err
		}
		return "NOT " + s, nil
	case expr.Cmp:
		return b.cmp(t, alias, v)
	case expr.Rel:
		return b.rel(t, alias, v)
	}
	return "", fmt.Errorf("sqlsource: неизвестный узел %T", n)
}

func (b *builder) join(t *table, alias string, nodes []expr.Node, sep, empty string) (string, error) {
	if len(nodes) == 0 {
		return empty, nil
	}
	parts := make([]string, len(nodes))
	for i, n := range nodes {
		s, err := b.where(t, alias, n)
		if err != nil {
			return "", err
		}
		parts[i] = s
	}
	return "(" + strings.Join(parts, sep) + ")", nil
}

func (b *builder) list(v any) ([]string, error) {
	vals, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("sqlsource: ждали список, а %T", v)
	}
	out := make([]string, len(vals))
	for i, x := range vals {
		out[i] = b.param(x)
	}
	return out, nil
}

// likeEscape экранирует % _ ! для LIKE ... ESCAPE '!'.
func likeEscape(s string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s)
}

func (b *builder) cmp(t *table, alias string, c expr.Cmp) (string, error) {
	col, err := b.col(t, alias, c.Field)
	if err != nil {
		return "", err
	}
	notNull := func(cond string) string { return fmt.Sprintf("(%s IS NOT NULL AND %s)", col, cond) }
	switch c.Op {
	case expr.Eq:
		if c.Value == nil {
			return col + " IS NULL", nil
		}
		return notNull(col + " = " + b.param(c.Value)), nil
	case expr.Ne:
		if c.Value == nil {
			return col + " IS NOT NULL", nil
		}
		return fmt.Sprintf("(%s IS NULL OR %s <> %s)", col, col, b.param(c.Value)), nil
	case expr.Gt, expr.Gte, expr.Lt, expr.Lte:
		op := map[expr.Op]string{expr.Gt: ">", expr.Gte: ">=", expr.Lt: "<", expr.Lte: "<="}[c.Op]
		return notNull(fmt.Sprintf("%s %s %s", col, op, b.param(c.Value))), nil
	case expr.In, expr.Nin:
		ps, err := b.list(c.Value)
		if err != nil {
			return "", err
		}
		if len(ps) == 0 {
			if c.Op == expr.In {
				return "1=0", nil
			}
			return "1=1", nil
		}
		in := fmt.Sprintf("%s IN (%s)", col, strings.Join(ps, ", "))
		if c.Op == expr.In {
			return notNull(in), nil
		}
		return fmt.Sprintf("(%s IS NULL OR NOT %s)", col, in), nil
	case expr.Between:
		ps, err := b.list(c.Value)
		if err != nil || len(ps) != 2 {
			return "", fmt.Errorf("sqlsource: between ждёт два значения")
		}
		return notNull(fmt.Sprintf("%s BETWEEN %s AND %s", col, ps[0], ps[1])), nil
	case expr.IsNull:
		if want, _ := c.Value.(bool); want {
			return col + " IS NULL", nil
		}
		return col + " IS NOT NULL", nil
	case expr.Contains, expr.StartsWith:
		s, ok := c.Value.(string)
		if !ok {
			return "1=0", nil
		}
		pat := likeEscape(expr.Fold(s)) + "%"
		if c.Op == expr.Contains {
			pat = "%" + pat
		}
		return notNull(fmt.Sprintf("%s LIKE %s ESCAPE '!'", fold(col), b.param(pat))), nil
	case expr.Search:
		// каждое слово запроса — начало какого-то слова значения (как expr.SearchMatch)
		s, _ := c.Value.(string)
		words := strings.Fields(expr.Fold(s))
		if len(words) == 0 {
			return notNull("1=1"), nil
		}
		hay := b.s.dialect.Concat("' '", fold(col))
		parts := make([]string, len(words))
		for i, w := range words {
			parts[i] = fmt.Sprintf("%s LIKE %s ESCAPE '!'", hay, b.param("% "+likeEscape(w)+"%"))
		}
		return notNull(strings.Join(parts, " AND ")), nil
	}
	return "", fmt.Errorf("sqlsource: оператор %q не поддержан", c.Op)
}

// rel — фильтр через связь: EXISTS / NOT EXISTS / подсчёт подзапросом.
func (b *builder) rel(t *table, alias string, r expr.Rel) (string, error) {
	target, ok := b.s.tables[r.Target]
	if !ok {
		return "", fmt.Errorf("sqlsource: сущность %q не в этой базе", r.Target)
	}
	local, err := b.col(t, alias, r.LocalKey)
	if err != nil {
		return "", err
	}
	ta := b.nextAlias()
	remote, err := b.col(target, ta, r.TargetKey)
	if err != nil {
		return "", err
	}
	cond, err := b.where(target, ta, r.Filter)
	if err != nil {
		return "", err
	}
	from := fmt.Sprintf("FROM %s %s WHERE %s = %s AND %s", b.s.dialect.Quote(target.name), ta, remote, local, cond)
	switch r.Quant {
	case expr.Any:
		return "EXISTS (SELECT 1 " + from + ")", nil
	case expr.None:
		return "NOT EXISTS (SELECT 1 " + from + ")", nil
	case expr.Count:
		op := map[expr.Op]string{expr.Eq: "=", expr.Ne: "<>", expr.Gt: ">", expr.Gte: ">=", expr.Lt: "<", expr.Lte: "<="}[r.CountOp]
		if op == "" {
			return "", fmt.Errorf("sqlsource: count %q не поддержан", r.CountOp)
		}
		return fmt.Sprintf("(SELECT COUNT(*) %s) %s %s", from, op, b.param(r.CountValue)), nil
	}
	return "", fmt.Errorf("sqlsource: квантор %q не поддержан", r.Quant)
}

// orderBy — NULL в конце при любом направлении.
func (b *builder) orderBy(exprs []string, keys []source.SortKey) string {
	parts := make([]string, 0, 2*len(keys))
	for i, k := range keys {
		dir := ""
		if k.Desc {
			dir = " DESC"
		}
		parts = append(parts, fmt.Sprintf("(%s IS NULL)", exprs[i]), exprs[i]+dir)
	}
	return strings.Join(parts, ", ")
}

// after — записи строго после кортежа after в порядке keys (NULL в конце).
func (b *builder) after(cols []string, keys []source.SortKey, after []any) string {
	var ors []string
	for i := range keys {
		if i >= len(after) {
			break
		}
		var ands []string
		for j := range i {
			if after[j] == nil {
				ands = append(ands, cols[j]+" IS NULL")
			} else {
				ands = append(ands, fmt.Sprintf("%s = %s", cols[j], b.param(after[j])))
			}
		}
		if after[i] == nil {
			continue // после NULL на этом ключе — только равные (NULL), их задают следующие ключи
		}
		op := ">"
		if keys[i].Desc {
			op = "<"
		}
		ands = append(ands, fmt.Sprintf("(%s %s %s OR %s IS NULL)", cols[i], op, b.param(after[i]), cols[i]))
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	if len(ors) == 0 {
		return "1=0"
	}
	return "(" + strings.Join(ors, " OR ") + ")"
}
