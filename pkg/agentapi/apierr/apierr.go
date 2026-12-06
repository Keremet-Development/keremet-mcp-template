// Package apierr — единая модель ошибок (docs/agent-api/errors.md).
//
// Код — канонический код gRPC (класс ошибки), причина — стабильная строка UPPER_SNAKE (что именно),
// сообщение и подсказка — для модели, по-русски. Одна и та же ошибка кодируется в MCP (isError +
// structuredContent.error), REST (RFC 9457) и gRPC.
package apierr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Code — канонический код gRPC.
type Code string

const (
	InvalidArgument    Code = "INVALID_ARGUMENT"
	FailedPrecondition Code = "FAILED_PRECONDITION"
	OutOfRange         Code = "OUT_OF_RANGE"
	Unauthenticated    Code = "UNAUTHENTICATED"
	PermissionDenied   Code = "PERMISSION_DENIED"
	NotFound           Code = "NOT_FOUND"
	AlreadyExists      Code = "ALREADY_EXISTS"
	Aborted            Code = "ABORTED"
	ResourceExhausted  Code = "RESOURCE_EXHAUSTED"
	Cancelled          Code = "CANCELLED"
	Unknown            Code = "UNKNOWN"
	Internal           Code = "INTERNAL"
	DataLoss           Code = "DATA_LOSS"
	Unimplemented      Code = "UNIMPLEMENTED"
	Unavailable        Code = "UNAVAILABLE"
	DeadlineExceeded   Code = "DEADLINE_EXCEEDED"
)

// Причины. Список открытый: система может добавлять свои, но эти значат одно и то же везде.
const (
	// Чтение.
	ReasonUnknownField        = "UNKNOWN_FIELD"
	ReasonFieldNotFilterable  = "FIELD_NOT_FILTERABLE"
	ReasonFieldNotSortable    = "FIELD_NOT_SORTABLE"
	ReasonFieldNotGroupable   = "FIELD_NOT_GROUPABLE"
	ReasonInvalidOperator     = "INVALID_OPERATOR"
	ReasonInvalidValue        = "INVALID_VALUE"
	ReasonValueNotFound       = "VALUE_NOT_FOUND"
	ReasonAmbiguousValue      = "AMBIGUOUS_VALUE"
	ReasonForbiddenField      = "FORBIDDEN_FIELD"
	ReasonQueryTooComplex     = "QUERY_TOO_COMPLEX"
	ReasonResultTooLarge      = "RESULT_TOO_LARGE"
	ReasonCursorInvalid       = "CURSOR_INVALID"
	ReasonCursorMismatch      = "CURSOR_MISMATCH"
	ReasonUnsupportedBySource = "UNSUPPORTED_BY_SOURCE"
	ReasonInvalidRequest      = "INVALID_REQUEST"

	// Запись.
	ReasonConfirmationExpired = "CONFIRMATION_EXPIRED"
	ReasonConsentInvalid      = "CONSENT_INVALID"
	ReasonTargetChanged       = "TARGET_CHANGED"
	ReasonActionInProgress    = "ACTION_IN_PROGRESS"
	ReasonActionFailed        = "ACTION_FAILED"

	// Вход.
	ReasonClientKeyInvalid = "CLIENT_KEY_INVALID"
	ReasonTokenMissing     = "TOKEN_MISSING"
	ReasonTokenExpired     = "TOKEN_EXPIRED"
	ReasonTokenInvalid     = "TOKEN_INVALID"
	ReasonIssuerUntrusted  = "ISSUER_UNTRUSTED"
	ReasonRoleNotAllowed   = "ROLE_NOT_ALLOWED"
	ReasonUserNotFound     = "USER_NOT_FOUND"
	ReasonRouteForbidden   = "ROUTE_FORBIDDEN"
	ReasonDiscoveryOnly    = "DISCOVERY_ONLY"

	// Система и сеть.
	ReasonUpstreamRejected    = "UPSTREAM_REJECTED"
	ReasonUpstreamTimeout     = "UPSTREAM_TIMEOUT"
	ReasonUpstreamUnavailable = "UPSTREAM_UNAVAILABLE"
	ReasonUpstreamBadResponse = "UPSTREAM_BAD_RESPONSE"
	ReasonRateLimited         = "RATE_LIMITED"
	ReasonInternalError       = "INTERNAL_ERROR"
	ReasonCancelled           = "CANCELLED"
)

// FieldViolation — что не так с конкретным аргументом.
type FieldViolation struct {
	Field       string   `json:"field"`
	Description string   `json:"description"`
	Suggestions []string `json:"suggestions,omitempty"`
}

// Upstream — что ответила система (только статус и её request id, тело — никогда).
type Upstream struct {
	Status    int    `json:"status,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// Details — детали ошибки. Пустые поля в JSON не попадают.
type Details struct {
	FieldViolations []FieldViolation `json:"field_violations,omitempty"`
	Candidates      []string         `json:"candidates,omitempty"`
	Limits          map[string]any   `json:"limits,omitempty"`
	Upstream        *Upstream        `json:"upstream,omitempty"`
	// Confirmation — новая подготовка действия (CONFIRMATION_EXPIRED, TARGET_CHANGED).
	Confirmation any `json:"confirmation,omitempty"`
}

func (d Details) empty() bool {
	return len(d.FieldViolations) == 0 && len(d.Candidates) == 0 && len(d.Limits) == 0 &&
		d.Upstream == nil && d.Confirmation == nil
}

// Error — ошибка операции.
type Error struct {
	Code       Code
	Reason     string
	Message    string
	Hint       string
	Retryable  bool
	RetryAfter time.Duration
	Details    Details
	RequestID  string

	cause error
}

// New — ошибка с кодом, причиной и сообщением. Retryable выставляется по коду, его можно поменять.
func New(code Code, reason, message string) *Error {
	return &Error{Code: code, Reason: reason, Message: message, Retryable: defaultRetryable(code)}
}

// Newf — то же с форматом.
func Newf(code Code, reason, format string, args ...any) *Error {
	return New(code, reason, fmt.Sprintf(format, args...))
}

// WithHint — что делать модели.
func (e *Error) WithHint(hint string) *Error { e.Hint = hint; return e }

// WithRetry — повторять ли и когда.
func (e *Error) WithRetry(retryable bool, after time.Duration) *Error {
	e.Retryable, e.RetryAfter = retryable, after
	return e
}

// WithViolation добавляет ошибку аргумента.
func (e *Error) WithViolation(field, description string, suggestions ...string) *Error {
	e.Details.FieldViolations = append(e.Details.FieldViolations,
		FieldViolation{Field: field, Description: description, Suggestions: suggestions})
	return e
}

// WithCandidates — варианты значения (неоднозначное, не найденное).
func (e *Error) WithCandidates(c ...string) *Error { e.Details.Candidates = c; return e }

// WithLimits — какие лимиты превышены.
func (e *Error) WithLimits(l map[string]any) *Error { e.Details.Limits = l; return e }

// WithUpstream — статус системы.
func (e *Error) WithUpstream(status int, requestID string) *Error {
	e.Details.Upstream = &Upstream{Status: status, RequestID: requestID}
	return e
}

// WithConfirmation — новая подготовка действия.
func (e *Error) WithConfirmation(c any) *Error { e.Details.Confirmation = c; return e }

// WithCause — исходная ошибка: в журнал, не модели.
func (e *Error) WithCause(err error) *Error { e.cause = err; return e }

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s/%s: %s: %v", e.Code, e.Reason, e.Message, e.cause)
	}
	return fmt.Sprintf("%s/%s: %s", e.Code, e.Reason, e.Message)
}

// Unwrap — исходная ошибка.
func (e *Error) Unwrap() error { return e.cause }

// Text — то, что увидит модель в content: сообщение и подсказка.
func (e *Error) Text() string {
	if e.Hint == "" {
		return e.Message
	}
	return e.Message + " " + e.Hint
}

// HTTPStatus — HTTP-код по коду ошибки (errors.md, раздел 3).
func (e *Error) HTTPStatus() int { return HTTPStatus(e.Code) }

// Body — объект ошибки для structuredContent.error и тела REST.
func (e *Error) Body() map[string]any {
	b := map[string]any{
		"code":      e.Code,
		"reason":    e.Reason,
		"message":   e.Message,
		"retryable": e.Retryable,
	}
	if e.Hint != "" {
		b["hint"] = e.Hint
	}
	if e.RetryAfter > 0 {
		b["retry_after_ms"] = e.RetryAfter.Milliseconds()
	}
	if !e.Details.empty() {
		b["details"] = e.Details
	}
	if e.RequestID != "" {
		b["request_id"] = e.RequestID
	}
	return b
}

// Problem — тело application/problem+json (RFC 9457) для REST.
func (e *Error) Problem() map[string]any {
	b := e.Body()
	b["type"] = "urn:infocom:error:" + e.Reason
	b["title"] = e.Message
	b["status"] = e.HTTPStatus()
	return b
}

// As приводит любую ошибку к *Error: своя — как есть, отмена и срок контекста — по коду,
// остальное — внутренняя ошибка без подробностей (подробности — в cause, для журнала).
func As(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	switch {
	case errors.Is(err, context.Canceled):
		return New(Cancelled, ReasonCancelled, "Вызов отменён.").WithCause(err)
	case errors.Is(err, context.DeadlineExceeded):
		return New(DeadlineExceeded, ReasonUpstreamTimeout, "Не уложились по времени.").
			WithHint("Сузьте запрос (фильтр, меньше полей или записей) и повторите.").WithCause(err)
	}
	return New(Internal, ReasonInternalError, "Внутренняя ошибка сервера.").
		WithHint("Повторять бессмысленно; сообщите человеку, что данные сейчас недоступны.").WithCause(err)
}

// HTTPStatus — соответствие кода HTTP-статусу.
func HTTPStatus(c Code) int {
	switch c {
	case InvalidArgument, FailedPrecondition, OutOfRange:
		return http.StatusBadRequest
	case Unauthenticated:
		return http.StatusUnauthorized
	case PermissionDenied:
		return http.StatusForbidden
	case NotFound:
		return http.StatusNotFound
	case AlreadyExists, Aborted:
		return http.StatusConflict
	case ResourceExhausted:
		return http.StatusTooManyRequests
	case Cancelled:
		return 499
	case Unimplemented:
		return http.StatusNotImplemented
	case Unavailable:
		return http.StatusServiceUnavailable
	case DeadlineExceeded:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

func defaultRetryable(c Code) bool {
	switch c {
	case Aborted, ResourceExhausted, Unavailable, DeadlineExceeded:
		return true
	}
	return false
}
