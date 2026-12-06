# Ошибки

Одна модель ошибок на все системы и транспорты. Основа — канонические коды gRPC (их 16, у каждого есть
однозначное HTTP-соответствие) и модель ошибок Google AIP-193: **код** (что за класс) + **причина** (что именно,
стабильная строка) + детали. Модели — короткое сообщение и что сделать.

## 1. Два уровня

| Уровень | Когда | Как отвечаем |
|---|---|---|
| **Транспорт** (HTTP, JSON-RPC) | запрос нельзя принять: нет входа, сервер недоступен, сломан JSON-RPC | HTTP-код + JSON-RPC `error` |
| **Операция** (инструмент) | запрос принят, но операция не удалась: аргументы, права на запись, система ответила ошибкой | HTTP 200, `result.isError: true`, ошибка в `structuredContent.error` |

Почему операция — не HTTP-код: платформа на 401/403/5xx от MCP-сервера считает недоступным **весь сервер**
(просит войти заново, выключает инструменты). Ошибка одной операции не должна так действовать.

### HTTP-коды эндпоинта `/mcp`

| Код | Когда |
|---|---|
| 200 | ответ JSON-RPC (в том числе с ошибкой операции) |
| 202 | уведомление (без `id`) |
| 400 | не JSON, не JSON-RPC 2.0 (`-32700`, `-32600`) |
| 401 | нет или неверный ключ клиента; нет, просрочен, неверен токен человека; **токен отвергла система** в режиме сквозного токена. С `WWW-Authenticate: Bearer error="invalid_token"` |
| 403 | человек не допущен к вызовам (роль, нет в системе) — `tools/call`, `resources/read`, `prompts/get` |
| 404 | не тот путь |
| 405 | `GET` (поток SSE не поддерживается) — `Allow: POST, DELETE` |
| 406, 415 | неверные `Accept`, `Content-Type` |
| 413 | тело больше лимита (по умолчанию 1 МБ) |
| 429 | лимит запросов **к серверу** + `Retry-After` |
| 500 | внутренняя ошибка до разбора запроса (ключи JWKS недоступны и т. п.) |
| 503 | сервер не готов (`/readyz` не пройдена), перегружен + `Retry-After` |

JSON-RPC: `-32700` разбор, `-32600` запрос, `-32601` метод, `-32602` параметры (неизвестный инструмент),
`-32603` внутренняя.

## 2. Объект ошибки операции

```json
{
  "content": [{"type": "text", "text": "Поле «statuss» не найдено. Есть: status, stage, deadline. Исправьте аргументы и повторите."}],
  "isError": true,
  "structuredContent": {
    "error": {
      "code": "INVALID_ARGUMENT",
      "reason": "UNKNOWN_FIELD",
      "message": "Поле «statuss» не найдено.",
      "hint": "Исправьте аргументы и повторите. Похожее поле: status.",
      "retryable": false,
      "retry_after_ms": null,
      "details": {
        "field_violations": [{"field": "filter.statuss", "description": "нет такого поля", "suggestions": ["status"]}]
      },
      "request_id": "01JF…"
    }
  }
}
```

| Поле | Обязательно | Что |
|---|---|---|
| `code` | да | канонический код (раздел 3) |
| `reason` | да | причина (раздел 4), `UPPER_SNAKE`, стабильна — по ней ветвится код в песочнице |
| `message` | да | что случилось, по-русски, до 300 символов, без внутренностей |
| `hint` | желательно | что сделать модели: исправить, повторить позже, спросить человека, сдаться |
| `retryable` | да | имеет ли смысл повторить **тот же** вызов |
| `retry_after_ms` | нет | когда повторять |
| `details` | нет | `field_violations`, `candidates` (неоднозначное значение), `limits`, `upstream`, `confirmation` |
| `request_id` | да | для поиска в журнале |

`content[0].text` = `message` + `hint` — для моделей и клиентов, которые не читают `structuredContent`.

## 3. Коды

| Код | HTTP | Повторять | Значит для модели |
|---|---|---|---|
| `INVALID_ARGUMENT` | 400 | нет | исправь аргументы |
| `FAILED_PRECONDITION` | 400 | нет | состояние не позволяет (конкурс уже закрыт); не повторяй без изменений |
| `OUT_OF_RANGE` | 400 | нет | за пределами (страница, дата) |
| `UNAUTHENTICATED` | 401 | нет | вход недействителен — сказать человеку войти заново |
| `PERMISSION_DENIED` | 403 | нет | нельзя этому человеку — сказать человеку, не обходить |
| `NOT_FOUND` | 404 | нет | нет такой записи (или не видна) |
| `ALREADY_EXISTS` | 409 | нет | уже есть |
| `ABORTED` | 409 | да | конфликт одновременных изменений, повтор после чтения |
| `RESOURCE_EXHAUSTED` | 429 | да, после `retry_after_ms` | лимит; или запрос слишком тяжёлый (`reason` скажет) |
| `CANCELLED` | 499 | нет | вызов отменён |
| `UNKNOWN` | 500 | нет | непонятный ответ |
| `INTERNAL` | 500 | нет | ошибка сервера или системы |
| `DATA_LOSS` | 500 | нет | данные повреждены |
| `UNIMPLEMENTED` | 501 | нет | не поддерживается (оператор у этого источника) |
| `UNAVAILABLE` | 503 | да | система недоступна — повторить позже |
| `DEADLINE_EXCEEDED` | 504 | да (чтение) | не уложились по времени; сузить запрос |

## 4. Причины

### Чтение ([query.md](query.md))

| Причина | Код | Детали |
|---|---|---|
| `UNKNOWN_FIELD` | `INVALID_ARGUMENT` | `field_violations[].suggestions` — похожие |
| `FIELD_NOT_FILTERABLE`, `FIELD_NOT_SORTABLE`, `FIELD_NOT_GROUPABLE` | `INVALID_ARGUMENT` | какие можно |
| `INVALID_OPERATOR` | `INVALID_ARGUMENT` | операторы этого типа |
| `INVALID_VALUE` | `INVALID_ARGUMENT` | ожидаемый формат |
| `VALUE_NOT_FOUND` | `INVALID_ARGUMENT` | `candidates` — похожие значения справочника |
| `AMBIGUOUS_VALUE` | `INVALID_ARGUMENT` | `candidates` — все совпавшие (до 10) |
| `FORBIDDEN_FIELD` | `PERMISSION_DENIED` | — (не перечисляем, что скрыто) |
| `QUERY_TOO_COMPLEX` | `RESOURCE_EXHAUSTED` | `limits`: что превышено и на сколько урезать; `retryable: false` |
| `RESULT_TOO_LARGE` | `RESOURCE_EXHAUSTED` | убрать поля или `expand`; `retryable: false` |
| `CURSOR_INVALID`, `CURSOR_MISMATCH` | `INVALID_ARGUMENT` | начать без `cursor` |
| `UNSUPPORTED_BY_SOURCE` | `UNIMPLEMENTED` | что из запроса источник не умеет |

### Запись ([actions.md](actions.md))

| Причина | Код | Детали |
|---|---|---|
| `CONFIRMATION_EXPIRED` | `FAILED_PRECONDITION` | `confirmation` — новая подготовка |
| `CONSENT_INVALID` | `PERMISSION_DENIED` | — |
| `TARGET_CHANGED` | `ABORTED` | `confirmation` — новая подготовка; `retryable: false` (нужен человек) |
| `ACTION_IN_PROGRESS` | `ABORTED` | `retryable: true` |
| `ACTION_FAILED` | по ошибке выполнения | `upstream`, если есть |

`confirmation_required`, `done`, `already_done` — не ошибки, а `status` успешного ответа.

### Вход ([auth.md](auth.md))

`CLIENT_KEY_INVALID`, `TOKEN_MISSING`, `TOKEN_EXPIRED`, `TOKEN_INVALID`, `ISSUER_UNTRUSTED` → `UNAUTHENTICATED`;
`ROLE_NOT_ALLOWED`, `USER_NOT_FOUND`, `ROUTE_FORBIDDEN` → `PERMISSION_DENIED`.
На уровне транспорта — HTTP 401/403 с этим объектом в теле `error.data`.

### Система и сеть

| Причина | Код |
|---|---|
| `UPSTREAM_REJECTED` | по таблице раздела 5 |
| `UPSTREAM_TIMEOUT` | `DEADLINE_EXCEEDED` |
| `UPSTREAM_UNAVAILABLE` | `UNAVAILABLE` |
| `UPSTREAM_BAD_RESPONSE` | `UNKNOWN` |
| `RATE_LIMITED` | `RESOURCE_EXHAUSTED` |
| `INTERNAL_ERROR` | `INTERNAL` |

## 5. Ответы вышестоящей системы (прокси)

### HTTP-статус → код

| Статус системы | Код | Причина | Примечание |
|---|---|---|---|
| 2xx | — | — | кроме «ошибки в 200» (ниже) |
| 3xx | `INTERNAL` | `UPSTREAM_BAD_RESPONSE` | редиректы не следуем: неверный адрес системы |
| 400 | `INVALID_ARGUMENT` | `UPSTREAM_REJECTED` | |
| 401 | `UNAUTHENTICATED` | `TOKEN_INVALID` | сквозной токен — HTTP 401 эндпоинта; служебный ключ — `INTERNAL` (ошибка настройки, человеку не поможет вход) |
| 402 | `FAILED_PRECONDITION` | `UPSTREAM_REJECTED` | |
| 403 | `PERMISSION_DENIED` | `UPSTREAM_REJECTED` | |
| 404, 410 | `NOT_FOUND` | `UPSTREAM_REJECTED` | |
| 405, 501 | `UNIMPLEMENTED` | `UPSTREAM_REJECTED` | |
| 406, 415 | `INTERNAL` | `UPSTREAM_BAD_RESPONSE` | ошибка прокси, не модели |
| 408 | `DEADLINE_EXCEEDED` | `UPSTREAM_TIMEOUT` | |
| 409 | `ABORTED` | `UPSTREAM_REJECTED` | `ALREADY_EXISTS`, если тело так говорит |
| 412, 428 | `FAILED_PRECONDITION` (`TARGET_CHANGED` для команд) | | |
| 413, 414, 431 | `INVALID_ARGUMENT` | `UPSTREAM_REJECTED` | запрос слишком большой — сузить |
| 422 | `INVALID_ARGUMENT` | `UPSTREAM_REJECTED` | ошибки полей → `field_violations` |
| 423 | `FAILED_PRECONDITION` | `UPSTREAM_REJECTED` | заблокировано |
| 429 | `RESOURCE_EXHAUSTED` | `RATE_LIMITED` | `Retry-After` → `retry_after_ms` |
| 451 | `PERMISSION_DENIED` | `UPSTREAM_REJECTED` | |
| 499 | `CANCELLED` | | |
| прочие 4xx | `FAILED_PRECONDITION` | `UPSTREAM_REJECTED` | |
| 500 | `INTERNAL` | `UPSTREAM_REJECTED` | |
| 502, 503 | `UNAVAILABLE` | `UPSTREAM_UNAVAILABLE` | `Retry-After` |
| 504 | `DEADLINE_EXCEEDED` | `UPSTREAM_TIMEOUT` | |
| прочие 5xx | `INTERNAL` | `UPSTREAM_REJECTED` | |

Таблица — по умолчанию; система может переопределить отдельные статусы и причины в настройках источника.

### Сеть

| Что | Код | Причина |
|---|---|---|
| соединение отвергнуто, DNS, сброс до ответа | `UNAVAILABLE` | `UPSTREAM_UNAVAILABLE` |
| тайм-аут соединения или ответа | `DEADLINE_EXCEEDED` | `UPSTREAM_TIMEOUT` |
| ошибка TLS (сертификат) | `INTERNAL` | `UPSTREAM_BAD_RESPONSE` |
| отмена вызова | `CANCELLED` | — |
| тело не разобралось (не JSON там, где ждём JSON), обрыв | `UNKNOWN` | `UPSTREAM_BAD_RESPONSE` |
| ответ больше лимита (по умолчанию 10 МБ) | `RESOURCE_EXHAUSTED` | `RESULT_TOO_LARGE` |

### Тело ошибки системы

Разборщики пробуются по очереди, первый узнавший формат побеждает:

| Формат | Признак | Что берём |
|---|---|---|
| RFC 9457 Problem Details | `application/problem+json` | `title`, `detail`, `errors` |
| Laravel | `{"message", "errors": {"поле": ["…"]}}` | `message`, `errors` → `field_violations` |
| `{"error": {"code", "message"}}`, `{"error": "…"}` | | `message`, код |
| `{"message": "…"}`, `{"errors": [{"message"}]}` | | `message` |
| gRPC status JSON | `{"code": n, "message", "details"}` | код, `message` |
| текст | `text/plain` | первые 200 символов, если похоже на фразу |

**Ошибка в 200**: у многих старых API успех — `200 {"success": false, "message": …}`. Источник объявляет
признак (путь и значение) и код для него.

### Что из ответа системы нельзя пропускать

- ключи `debug`, `trace`, `exception`, `file`, `line`, `sql`, `queries`, `stack` — выбрасываются всегда
  (урок api-nrk: `laravel-api-debugger` дописывал SQL с ПИН в каждый ответ);
- тело целиком — никогда; только `message` и `field_violations` после разбора, до 300 символов;
- адреса, хосты, IP, пути файлов — вырезаются из текста;
- `details.upstream` — только `status` и `request_id` системы.

## 6. Повторы

| Что | Политика |
|---|---|
| Чтение | сервер сам повторяет `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `RESOURCE_EXHAUSTED` с `Retry-After` ≤ 2 с: до 2 раз, экспонента с разбросом, в пределах общего времени вызова |
| Запись | **не повторяется автоматически**. Исключение — сетевая ошибка до получения ответа и система с `Idempotency-Key` |
| Модель | видит `retryable` и `retry_after_ms`; при `retryable: false` повтор тех же аргументов бессмыслен |

## 7. Другие транспорты

| Транспорт | Как передаётся та же ошибка |
|---|---|
| REST | HTTP-код из раздела 3, `application/problem+json`: `type: "urn:infocom:error:<reason>"`, `title` = `message`, `status`, `code`, `reason`, `hint`, `retryable`, `details`, `request_id` |
| gRPC | статус `code`, `message`; детали — `google.rpc.ErrorInfo{reason, domain: "infocom.kg", metadata}`, `BadRequest` (поля), `RetryInfo`, `Help` (hint) |
| GraphQL (если появится) | `errors[].extensions` = объект ошибки |
