// Package upstream — HTTP-клиент к API системы для прокси: стратегия доступа (forward, service, on_behalf,
// none), повторы чтения, разбор и вычистка ошибок системы в apierr по таблице errors.md.
package upstream

import (
	"net/http"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
)

// Mapping — что значит статус системы для модели.
type Mapping struct {
	Code   apierr.Code
	Reason string
	// Message — своё сообщение вместо общего (пусто — общее по коду).
	Message string
}

// StatusMap — переопределения таблицы по умолчанию (статус → смысл).
type StatusMap map[int]Mapping

// DefaultStatus — таблица errors.md, раздел 5. userToken — в систему ушёл токен человека (forward):
// тогда 401 — «войдите заново», иначе — ошибка настройки сервера.
func DefaultStatus(status int, userToken, write bool) Mapping {
	rej := func(c apierr.Code) Mapping { return Mapping{Code: c, Reason: apierr.ReasonUpstreamRejected} }
	switch {
	case status >= 300 && status < 400:
		return Mapping{Code: apierr.Internal, Reason: apierr.ReasonUpstreamBadResponse,
			Message: "Система перенаправила запрос: адрес системы в настройках сервера неверен."}
	}
	switch status {
	case http.StatusBadRequest:
		return rej(apierr.InvalidArgument)
	case http.StatusUnauthorized:
		if userToken {
			return Mapping{Code: apierr.Unauthenticated, Reason: apierr.ReasonTokenInvalid,
				Message: "Система не приняла ваш вход. Войдите заново."}
		}
		return Mapping{Code: apierr.Internal, Reason: apierr.ReasonUpstreamRejected,
			Message: "Система не приняла ключ сервера: ошибка настройки, обратитесь к администратору."}
	case http.StatusPaymentRequired:
		return rej(apierr.FailedPrecondition)
	case http.StatusForbidden, http.StatusUnavailableForLegalReasons:
		return rej(apierr.PermissionDenied)
	case http.StatusNotFound, http.StatusGone:
		return rej(apierr.NotFound)
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return rej(apierr.Unimplemented)
	case http.StatusNotAcceptable, http.StatusUnsupportedMediaType:
		return Mapping{Code: apierr.Internal, Reason: apierr.ReasonUpstreamBadResponse}
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return Mapping{Code: apierr.DeadlineExceeded, Reason: apierr.ReasonUpstreamTimeout}
	case http.StatusConflict:
		return rej(apierr.Aborted)
	case http.StatusPreconditionFailed, http.StatusPreconditionRequired:
		if write {
			return Mapping{Code: apierr.FailedPrecondition, Reason: apierr.ReasonTargetChanged,
				Message: "Запись изменилась с момента подготовки."}
		}
		return rej(apierr.FailedPrecondition)
	case http.StatusRequestEntityTooLarge, http.StatusRequestURITooLong, http.StatusRequestHeaderFieldsTooLarge:
		return Mapping{Code: apierr.InvalidArgument, Reason: apierr.ReasonUpstreamRejected,
			Message: "Запрос слишком большой для системы: сузьте его."}
	case http.StatusUnprocessableEntity:
		return rej(apierr.InvalidArgument)
	case http.StatusLocked:
		return rej(apierr.FailedPrecondition)
	case http.StatusTooManyRequests:
		return Mapping{Code: apierr.ResourceExhausted, Reason: apierr.ReasonRateLimited}
	case 499:
		return Mapping{Code: apierr.Cancelled, Reason: apierr.ReasonCancelled}
	case http.StatusInternalServerError:
		return rej(apierr.Internal)
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return Mapping{Code: apierr.Unavailable, Reason: apierr.ReasonUpstreamUnavailable}
	}
	if status >= 500 {
		return rej(apierr.Internal)
	}
	return rej(apierr.FailedPrecondition)
}

// defaultMessage — сообщение по коду, если система ничего внятного не сказала.
func defaultMessage(c apierr.Code) string {
	switch c {
	case apierr.InvalidArgument:
		return "Система отклонила аргументы запроса."
	case apierr.PermissionDenied:
		return "Система не разрешает это действие."
	case apierr.NotFound:
		return "Система не нашла запрошенное."
	case apierr.Unimplemented:
		return "Система не поддерживает этот запрос."
	case apierr.DeadlineExceeded:
		return "Система не ответила вовремя."
	case apierr.Aborted:
		return "Конфликт с текущим состоянием записи в системе."
	case apierr.ResourceExhausted:
		return "Слишком много запросов к системе."
	case apierr.Unavailable:
		return "Система временно недоступна."
	case apierr.Cancelled:
		return "Запрос отменён."
	case apierr.FailedPrecondition:
		return "Система не может выполнить запрос в текущем состоянии."
	}
	return "Ошибка в системе."
}
