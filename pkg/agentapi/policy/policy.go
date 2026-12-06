// Package policy — готовые права для описаний сущностей: доступ к сущности, область строк, видимость полей.
//
// Права — данные описания, а не код инструмента: движок применяет их везде (выборка, expand, фильтры
// через связи, сортировка, подсчёты). Своё правило — функция-адаптер (AccessFunc, RowFunc, FieldFunc).
package policy

import (
	"context"
	"fmt"
	"slices"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

// AccessFunc — доступ к сущности функцией.
type AccessFunc func(ctx context.Context, c caller.Caller, entity string) (bool, error)

// CanQuery реализует schema.AccessPolicy.
func (f AccessFunc) CanQuery(ctx context.Context, c caller.Caller, entity string) (bool, error) {
	return f(ctx, c, entity)
}

// RowFunc — область строк функцией.
type RowFunc func(ctx context.Context, c caller.Caller, entity string) (expr.Node, error)

// Scope реализует schema.RowPolicy.
func (f RowFunc) Scope(ctx context.Context, c caller.Caller, entity string) (expr.Node, error) {
	return f(ctx, c, entity)
}

// FieldFunc — видимость поля функцией.
type FieldFunc func(ctx context.Context, c caller.Caller, entity, field string) (schema.Visibility, error)

// Visibility реализует schema.FieldPolicy.
func (f FieldFunc) Visibility(ctx context.Context, c caller.Caller, entity, field string) (schema.Visibility, error) {
	return f(ctx, c, entity, field)
}

// Everyone — сущность видна всем, даже без человека (открытые данные).
func Everyone() schema.AccessPolicy {
	return AccessFunc(func(context.Context, caller.Caller, string) (bool, error) { return true, nil })
}

// Authenticated — сущность видна любому вошедшему человеку.
func Authenticated() schema.AccessPolicy {
	return AccessFunc(func(_ context.Context, c caller.Caller, _ string) (bool, error) { return c.User != nil, nil })
}

// ByRole — сущность видна людям с одной из ролей.
func ByRole(roles ...string) schema.AccessPolicy {
	return AccessFunc(func(_ context.Context, c caller.Caller, _ string) (bool, error) { return c.HasRole(roles...), nil })
}

// Checker — проверка права в самой системе (например, PermissionManager по имени маршрута API).
type Checker func(ctx context.Context, c caller.Caller, permission string) (bool, error)

// ByPermission — сущность видна, если у человека есть право permission (маршрут, действие).
func ByPermission(permission string, check Checker) schema.AccessPolicy {
	return AccessFunc(func(ctx context.Context, c caller.Caller, _ string) (bool, error) {
		if c.User == nil {
			return false, nil
		}
		return check(ctx, c, permission)
	})
}

// AllOf — видна, если пускают все правила.
func AllOf(ps ...schema.AccessPolicy) schema.AccessPolicy {
	return AccessFunc(func(ctx context.Context, c caller.Caller, entity string) (bool, error) {
		for _, p := range ps {
			ok, err := p.CanQuery(ctx, c, entity)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	})
}

// AnyOf — видна, если пускает хотя бы одно правило.
func AnyOf(ps ...schema.AccessPolicy) schema.AccessPolicy {
	return AccessFunc(func(ctx context.Context, c caller.Caller, entity string) (bool, error) {
		for _, p := range ps {
			ok, err := p.CanQuery(ctx, c, entity)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	})
}

// Nobody — ни одной строки (для ветвей «нет прав»).
var Nobody expr.Node = expr.Const(false)

// OwnedBy — «мои» строки: field = значение из вызывающего (id человека, его ПИН). Нет человека — ничего.
// Значение берётся из Caller, а не из аргументов: обойти фильтр запросом нельзя.
func OwnedBy(field string, value func(c caller.Caller) any) schema.RowPolicy {
	return RowFunc(func(_ context.Context, c caller.Caller, _ string) (expr.Node, error) {
		if c.User == nil {
			return Nobody, nil
		}
		v := value(c)
		if v == nil || v == "" {
			return Nobody, nil
		}
		return expr.Cmp{Field: field, Op: expr.Eq, Value: v}, nil
	})
}

// OwnedByUser — field = id человека в системе.
func OwnedByUser(field string) schema.RowPolicy {
	return OwnedBy(field, func(c caller.Caller) any { return c.User.ID })
}

// InAttr — строки, где field входит в список из атрибута человека (например, госорганы:
// Attrs["state_ids"]). Пустой список или нет атрибута — ничего.
func InAttr(field, attr string) schema.RowPolicy {
	return RowFunc(func(_ context.Context, c caller.Caller, _ string) (expr.Node, error) {
		if c.User == nil {
			return Nobody, nil
		}
		list := toList(c.User.Attrs[attr])
		if len(list) == 0 {
			return Nobody, nil
		}
		return expr.Cmp{Field: field, Op: expr.In, Value: list}, nil
	})
}

// Unrestricted — все строки.
func Unrestricted() schema.RowPolicy {
	return RowFunc(func(context.Context, caller.Caller, string) (expr.Node, error) { return nil, nil })
}

// UnlessRole — людям с ролью — все строки, остальным — по правилу p (админ видит все госорганы).
func UnlessRole(p schema.RowPolicy, roles ...string) schema.RowPolicy {
	return RowFunc(func(ctx context.Context, c caller.Caller, entity string) (expr.Node, error) {
		if c.HasRole(roles...) {
			return nil, nil
		}
		return p.Scope(ctx, c, entity)
	})
}

// Rows — все правила сразу (И).
func Rows(ps ...schema.RowPolicy) schema.RowPolicy {
	return RowFunc(func(ctx context.Context, c caller.Caller, entity string) (expr.Node, error) {
		var nodes []expr.Node
		for _, p := range ps {
			n, err := p.Scope(ctx, c, entity)
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, n)
		}
		return expr.Simplify(expr.Conj(nodes...)), nil
	})
}

// HiddenUnless — поле видно только людям с ролью.
func HiddenUnless(roles ...string) schema.FieldPolicy {
	return visibleUnless(schema.Hidden, roles)
}

// MaskedUnless — поле видно целиком людям с ролью, остальным — маскированным.
func MaskedUnless(roles ...string) schema.FieldPolicy {
	return visibleUnless(schema.Masked, roles)
}

func visibleUnless(otherwise schema.Visibility, roles []string) schema.FieldPolicy {
	return FieldFunc(func(_ context.Context, c caller.Caller, _, _ string) (schema.Visibility, error) {
		if c.HasRole(roles...) {
			return schema.Visible, nil
		}
		return otherwise, nil
	})
}

// MaskMiddle — маска «2010****1234»: видны первые и последние n символов.
func MaskMiddle(n int) func(any) any {
	return func(v any) any {
		if v == nil {
			return nil
		}
		r := []rune(fmt.Sprint(v))
		if len(r) <= 2*n {
			return "***"
		}
		return string(r[:n]) + "****" + string(r[len(r)-n:])
	}
}

func toList(v any) []any {
	switch l := v.(type) {
	case []any:
		return slices.Clone(l)
	case []string:
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	case []int:
		out := make([]any, len(l))
		for i, n := range l {
			out[i] = int64(n)
		}
		return out
	case []int64:
		out := make([]any, len(l))
		for i, n := range l {
			out[i] = n
		}
		return out
	case nil:
		return nil
	}
	return []any{v}
}
