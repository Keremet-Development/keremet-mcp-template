// Package action — запись: команды с подтверждением человека (actions.md).
//
// Команда — одна бизнес-операция. Gate проводит её через протокол: первый вызов — подготовка (права,
// последствия, ожидающее действие), согласие человека подписывает чат, повторный вызов с согласием —
// выполнение ровно один раз.
package action

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// Spec — описание команды для MCP.
type Spec struct {
	// Name — имя инструмента: selection_close.
	Name string
	// Title — людям: «Закрывает конкурс».
	Title string
	// Description — модели: что делает, когда вызывать.
	Description string
	// InputSchema — схема аргументов; nil — из типа аргументов (NewCommand).
	InputSchema map[string]any
	// Destructive — удаляет или необратимо меняет.
	Destructive bool
	// Super — доступна суперроли клиента (caller.User.Super). По умолчанию нет: суперроль только читает,
	// команды ей открывают по просьбе ответственных лиц системы. Authorize команды всё равно вызывается.
	Super bool
}

// Change — одно изменение, которое увидит человек.
type Change struct {
	Entity string `json:"entity"`
	ID     any    `json:"id"`
	Field  string `json:"field,omitempty"`
	From   any    `json:"from,omitempty"`
	To     any    `json:"to,omitempty"`
}

// Preview — последствия, посчитанные без изменений.
type Preview struct {
	// Summary — текст сервера для человека, до 500 символов. Текст от модели — только через Quote.
	Summary      string
	Changes      []Change
	Affected     int
	Irreversible bool
	// Versions — версии затронутых записей (updated_at, etag): Execute сверяет их.
	Versions map[string]string
}

// Command — бизнес-операция.
type Command interface {
	Spec() Spec
	// Authorize — права на конкретные записи. Ошибка — *apierr.Error.
	Authorize(ctx context.Context, c caller.Caller, args json.RawMessage) error
	// Preview — последствия без изменений.
	Preview(ctx context.Context, c caller.Caller, args json.RawMessage) (*Preview, error)
	// Execute — выполнить. versions — из Preview; изменились — ErrTargetChanged.
	// key — ключ идемпотентности (action_id): передайте системе как Idempotency-Key, если она умеет.
	Execute(ctx context.Context, c caller.Caller, args json.RawMessage, versions map[string]string, key string) (any, error)
}

// ErrTargetChanged — записи изменились с подготовки.
var ErrTargetChanged = errors.New("action: записи изменились с подготовки")

// Typed — команда с аргументами типа A: схема и разбор — из типа.
type Typed[A any] struct {
	Def         Spec
	AuthorizeFn func(ctx context.Context, c caller.Caller, args A) error
	PreviewFn   func(ctx context.Context, c caller.Caller, args A) (*Preview, error)
	ExecuteFn   func(ctx context.Context, c caller.Caller, args A, versions map[string]string, key string) (any, error)
}

// Spec реализует Command: схема из типа A, если не задана.
func (t *Typed[A]) Spec() Spec {
	s := t.Def
	if s.InputSchema == nil {
		if sc, err := jsonschema.For[A](nil); err == nil {
			b, _ := json.Marshal(sc)
			_ = json.Unmarshal(b, &s.InputSchema)
		}
	}
	return s
}

func (t *Typed[A]) parse(raw json.RawMessage) (A, error) {
	var a A
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidRequest, "Аргументы команды: "+err.Error()).WithRetry(false, 0)
	}
	return a, nil
}

// Authorize реализует Command.
func (t *Typed[A]) Authorize(ctx context.Context, c caller.Caller, raw json.RawMessage) error {
	a, err := t.parse(raw)
	if err != nil || t.AuthorizeFn == nil {
		return err
	}
	return t.AuthorizeFn(ctx, c, a)
}

// Preview реализует Command.
func (t *Typed[A]) Preview(ctx context.Context, c caller.Caller, raw json.RawMessage) (*Preview, error) {
	a, err := t.parse(raw)
	if err != nil {
		return nil, err
	}
	return t.PreviewFn(ctx, c, a)
}

// Execute реализует Command.
func (t *Typed[A]) Execute(ctx context.Context, c caller.Caller, raw json.RawMessage, versions map[string]string, key string) (any, error) {
	a, err := t.parse(raw)
	if err != nil {
		return nil, err
	}
	return t.ExecuteFn(ctx, c, a, versions, key)
}

// Quote — текст от модели или человека внутри summary: в «…», до 200 символов, без переводов строк.
// Так он не выглядит словами системы.
func Quote(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.NewReplacer("«", "\"", "»", "\"").Replace(s)
	if utf8.RuneCountInString(s) > 200 {
		s = string([]rune(s)[:199]) + "…"
	}
	return "«" + s + "»"
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
