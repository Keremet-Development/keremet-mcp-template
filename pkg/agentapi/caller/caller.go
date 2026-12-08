// Package caller — кто вызывает сервер: клиент (платформа), человек и его токен.
//
// Caller собирает пакет auth при входе, а читают все остальные: права (policy), источники данных
// (токен для системы), подтверждение записи (кто готовил действие), журнал.
package caller

import (
	"context"
	"slices"
)

// Client — кто прислал запрос: платформа или другой клиент с ключом.
type Client struct {
	ID   string
	Name string
}

// User — человек, от имени которого идёт вызов.
type User struct {
	// ID — id человека в системе (для журнала и фильтров «мои»).
	ID string
	// Subject — sub токена (ПИН и т. п.). С ним сверяется согласие на запись.
	Subject string
	// Name — для whoami и журнала.
	Name string
	// Roles — роли человека в этой системе.
	Roles []string
	// Issuer — кто выдал токен (имя доверенного издателя); пусто — сквозной токен системы.
	Issuer string
	// Attrs — всё остальное, что нужно правам: организация, госорганы, уровень доступа.
	Attrs map[string]any
	// Super — суперроль клиента (у Kyzmat AI — role токена = KYZMAT_SUPER_R_ID): читает все сущности и строки
	// без проверки ролей и прав строк; команды — только помеченные Spec.Super. Поля с Visibility решает
	// сама политика поля (c.IsSuper()).
	Super bool
}

// Caller — вызывающий целиком.
type Caller struct {
	// Client — nil, если ключ клиента не проверяется.
	Client *Client
	// User — nil, если человека нет (открытые данные, служебный ключ).
	User *User
	// Token — токен человека как пришёл: уходит в систему при UPSTREAM_AUTH=forward.
	Token string
	// DiscoveryOnly — пришёл только ключ клиента без человека: список инструментов можно, вызовы — нет.
	DiscoveryOnly bool
	// Denied — человек вошёл, но не допущен (причина: ROLE_NOT_ALLOWED, USER_NOT_FOUND). Это не 401:
	// списки пустые, любой вызов — 403 (иначе платформа поймёт 401 как «войдите заново»).
	Denied string
}

// CanCall — можно ли вызывать инструменты (а не только смотреть список).
func (c Caller) CanCall() bool { return !c.DiscoveryOnly && c.Denied == "" }

// IsSuper — суперроль клиента (User.Super).
func (c Caller) IsSuper() bool { return c.User != nil && c.User.Super }

// HasRole — есть ли у человека одна из ролей.
func (c Caller) HasRole(roles ...string) bool {
	if c.User == nil {
		return false
	}
	for _, want := range roles {
		if slices.Contains(c.User.Roles, want) {
			return true
		}
	}
	return false
}

// Subject — sub человека или пусто.
func (c Caller) Subject() string {
	if c.User == nil {
		return ""
	}
	return c.User.Subject
}

// UserID — id человека в системе или пусто.
func (c Caller) UserID() string {
	if c.User == nil {
		return ""
	}
	return c.User.ID
}

// ClientID — id клиента или пусто.
func (c Caller) ClientID() string {
	if c.Client == nil {
		return ""
	}
	return c.Client.ID
}

type ctxKey struct{}

// With кладёт вызывающего в контекст.
func With(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

// From достаёт вызывающего из контекста. Нет — пустой Caller (никаких прав).
func From(ctx context.Context) Caller {
	c, _ := ctx.Value(ctxKey{}).(Caller)
	return c
}
