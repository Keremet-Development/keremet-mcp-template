// Package query — движок инструментов <сущность>_query (docs/agent-api/query.md).
//
// Конвейер: разбор аргументов (request) → проверка по схеме и правам (compile) → выполнение с учётом
// возможностей источника (exec, aggregate) → ответ в бюджете (shape). Схемы инструментов и их
// описания строятся из того же реестра (jsonschema).
package query

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
)

// Request — аргументы инструмента как пришли.
type Request struct {
	IDs       []any                  `json:"ids,omitempty"`
	Fields    []string               `json:"fields,omitempty"`
	Filter    map[string]any         `json:"filter,omitempty"`
	Expand    map[string]*ExpandSpec `json:"expand,omitempty"`
	Sort      []string               `json:"sort,omitempty"`
	Limit     *int                   `json:"limit,omitempty"`
	Cursor    string                 `json:"cursor,omitempty"`
	Aggregate *AggregateSpec         `json:"aggregate,omitempty"`
}

// ExpandSpec — вложенная связь.
type ExpandSpec struct {
	Fields []string               `json:"fields,omitempty"`
	Filter map[string]any         `json:"filter,omitempty"`
	Sort   []string               `json:"sort,omitempty"`
	Limit  *int                   `json:"limit,omitempty"`
	Expand map[string]*ExpandSpec `json:"expand,omitempty"`
}

// AggregateSpec — подсчёты.
type AggregateSpec struct {
	GroupBy []GroupBySpec  `json:"group_by,omitempty"`
	Metrics map[string]any `json:"metrics,omitempty"`
	Sort    []string       `json:"sort,omitempty"`
	Limit   *int           `json:"limit,omitempty"`
}

// GroupBySpec — поле группировки: строка или {"field", "by"}.
type GroupBySpec struct {
	Field string `json:"field"`
	By    string `json:"by,omitempty"`
}

// UnmarshalJSON принимает и строку, и объект.
func (g *GroupBySpec) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		g.Field = s
		return nil
	}
	type plain GroupBySpec
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("ожидается имя поля или {\"field\", \"by\"}")
	}
	*g = GroupBySpec(p)
	return nil
}

// ParseRequest разбирает аргументы. Неизвестный параметр — ошибка с подсказкой, а не молчание:
// модель должна узнать, что её параметр не работает.
func ParseRequest(raw []byte) (*Request, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return &Request{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var r Request
	if err := dec.Decode(&r); err != nil {
		return nil, decodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidRequest, "После аргументов лишние данные.")
	}
	return &r, nil
}

func decodeError(err error) *apierr.Error {
	msg := err.Error()
	e := apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidRequest, "Аргументы не разобрались.").
		WithHint("Исправьте аргументы по схеме инструмента и повторите.")
	if f, ok := strings.CutPrefix(msg, "json: unknown field "); ok {
		f = strings.Trim(f, `"`)
		return e.WithViolation(f, "нет такого параметра", "ids", "fields", "filter", "expand", "sort", "limit", "cursor", "aggregate")
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return e.WithViolation(te.Field, "ожидается "+jsonType(te.Type.String()))
	}
	return e.WithViolation("", msg)
}

func jsonType(goType string) string {
	switch {
	case strings.HasPrefix(goType, "[]"):
		return "массив"
	case strings.HasPrefix(goType, "map"), strings.HasPrefix(goType, "*query."), strings.HasPrefix(goType, "query."):
		return "объект"
	case goType == "int", goType == "*int":
		return "целое число"
	case goType == "string":
		return "строка"
	}
	return goType
}
