# Архитектура

Ядро не знает ни транспорта, ни источника данных, ни того, как устроены права системы. Всё это — интерфейсы,
которые подставляет команда. Описание ниже — на Go (эталон), в других языках — те же роли.

## 1. Конвейер

```
             MCP / REST / gRPC (адаптеры транспорта)
                          │ аргументы инструмента
                          ▼
 auth: Client + User ─► Caller
                          │
 query:   Parser ─► Query (AST) ─► Validator ─► Resolver ─► Planner + Cost ─► Executor ─► Shaper ─► Result
                         схема реестра │   права   │ справочники │   возможности   │  Source, BatchLoader │ бюджет, гриф
                                       ▼                                  источника     операторы в памяти
 action:  Command ─► ConfirmationGate (prepare | verify consent ─► claim ─► execute)
                                       │
 apierr:  любая ошибка ─► Error{code, reason, message, hint, retryable, details}
 observe: Observer — журнал и метрики на каждом шаге
```

## 2. Принципы SOLID на деле

| Принцип | Как соблюдён |
|---|---|
| **S** — одна ответственность | разбор, проверка, справочники, план, выполнение, формат ответа, права, подтверждение — отдельные типы |
| **O** — открыт для расширения | новая сущность — новое описание; новый источник — новая реализация `Source`; новый транспорт — адаптер. Ядро не меняется |
| **L** — подстановка | любой `Source` честно объявляет `Capabilities` и выполняет их полностью; набор тестов `sourcetest` проверяет это у каждой реализации |
| **I** — узкие интерфейсы | `Source`, `BatchSource`, `Counter`, `Aggregator`, `RelationFilterer` — отдельно; REST-источник не обязан уметь подсчёты |
| **D** — зависимость от абстракций | ядро зависит от интерфейсов; транспорты, источники и права системы — от ядра. Сборка — `fx` |

## 3. Пакеты

Библиотека — в `pkg/` (её подключают другие команды), приложения — в `cmd/`:

| Пакет | Что |
|---|---|
| `pkg/agentapi/schema` | `Entity`, `Field`, `Relation`, `Dictionary`, `Registry`; выгрузка JSON Schema (`inputSchema`, `outputSchema`) |
| `pkg/agentapi/query` | AST, разбор, проверка, план, стоимость, выполнение, формат ответа, курсор |
| `pkg/agentapi/source` | интерфейсы источника и возможности; `memsource` (тесты), `sourcetest` (обязательные тесты реализаций) |
| `pkg/agentapi/source/sqlsource` | SQL (Postgres, MySQL): фильтры, `EXISTS`, `GROUP BY`, keyset |
| `pkg/agentapi/source/restsource` | REST API системы: отображение запроса на параметры, пакет, параллельные запросы, кэш запроса |
| `pkg/agentapi/policy` | `AccessPolicy`, `RowPolicy`, `FieldPolicy`, гриф; готовые: по роли, по маршруту, «мои» |
| `pkg/agentapi/action` | `Command`, `ConfirmationGate`, `PendingStore` (Redis, память), `ConsentVerifier`, канонический JSON |
| `pkg/agentapi/auth` | стратегии клиента, человека, системы; `Caller`; проверка комбинаций |
| `pkg/agentapi/upstream` | HTTP-клиент к системе: стратегия входа, повторы, разбор ошибок, вычистка |
| `pkg/agentapi/apierr` | коды, причины, объект ошибки, кодирование в MCP, REST (RFC 9457), gRPC |
| `pkg/agentapi/mcpadapter` | инструменты `*_query` и команды из реестра в go-sdk MCP |
| `cmd/proxy` | пример: прокси к API системы |
| `cmd/standalone` | пример: самостоятельный сервер со своей базой |

Каждый пакет отдаёт свой `fx.Module`. Нынешние `internal/auth` и `internal/system` шаблона становятся
`pkg/agentapi/auth` (режимы `AUTH_MODE` — частные случаи осей входа) и `pkg/agentapi/upstream`.

Шаблон `kyzmat-ai/centrality/mcp-template` — готовая настройка поверх этой библиотеки для Kyzmat AI: издатель
`jwt` с JWKS Kyzmat, роли из `roles` по `SYSTEM_ID`, человек по ПИН. Своего ядра у него нет.

## 4. Описание данных

```go
type Entity struct {
    Name          string            // "selection" — в путях и ошибках
    Tool          string            // "selections_query"; пусто — только вложенная
    Title         string            // «Ищет конкурсы»
    Description   string            // для модели: что это, синонимы, что видно
    Key           string            // "id"
    Fields        []Field
    Relations     []Relation
    DefaultFields []string
    DefaultSort   []string
    Limits        Limits            // переопределение лимитов по умолчанию
    Source        source.Source
    Access        policy.AccessPolicy // кто вообще видит сущность
    Rows          policy.RowPolicy    // какие строки
    Public        bool                // открытые данные (для UPSTREAM_AUTH=service без человека)
}

type Field struct {
    Name           string           // "deadline", "position.name" не здесь — это путь через Relation
    Type           Type             // String, Integer, Number, Date, DateTime, Bool, Enum
    Description    string
    Filterable, Sortable, Groupable, Searchable bool
    Dictionary     Dictionary       // для Enum
    Computed       Computer         // вычисляемое; nil — из источника
    Visibility     policy.FieldPolicy // nil — видно всем, кто видит сущность
    Classification Classification   // "", public, internal, dsp, secret
    Deprecated     string           // чем заменить
}

type Relation struct {
    Name        string       // "candidates"
    Target      string       // имя сущности
    Cardinality Cardinality  // One, Many
    LocalKey, ForeignKey string
}

type Dictionary interface {
    Values(ctx context.Context) ([]DictValue, error)        // {Code, Labels{ru, ky}}
    Resolve(ctx context.Context, label string) (Resolution, error) // Exact | Ambiguous | NotFound + кандидаты
}
```

`Registry` собирает сущности, проверяет при запуске (пути, связи, типы, политики у `service`-сервера) и
отдаёт JSON Schema. Ошибка описания — сервер не стартует.

## 5. Источник

```go
type Source interface {
    Capabilities() Capabilities
    Fetch(ctx context.Context, q Fetch) (Page, error)          // фильтр, поля, сортировка, страница
}
type BatchSource interface {                                   // пакет по ключам — для expand и ids
    FetchByKeys(ctx context.Context, entity string, keys []any, fields []string) ([]Record, error)
}
type Counter interface    { Count(ctx context.Context, q Fetch) (int64, error) }
type Aggregator interface { Aggregate(ctx context.Context, q Aggregate) ([]Group, error) }

type Capabilities struct {
    Operators       map[string][]Operator // поле → что источник фильтрует сам
    RelationFilters bool                  // any/none/count на своей стороне (SQL EXISTS)
    Keyset          bool                  // курсор по ключу; иначе смещение
    Search          bool
    MaxBatch        int                   // 0 — нет пакетной выборки
    MaxConcurrency  int                   // параллельных запросов (REST)
}
```

**Планировщик** отдаёт источнику всё, что тот умеет (pushdown), остальное делает сам: фильтр, сортировку,
подсчёт в памяти — с лимитом строк (`MaxInMemoryRows`, по умолчанию 2000), иначе `UNSUPPORTED_BY_SOURCE`.

**Связи** — `BatchLoader`: ключи родителей собираются в пакет (`FetchByKeys` или `Fetch` с `in`), без пакетной
выборки — параллельно с `MaxConcurrency`, с кэшем на время запроса. N+1 нет ни у модели, ни в базе.

## 6. Права

```go
type AccessPolicy interface { CanQuery(ctx context.Context, c auth.Caller, entity string) bool }
type RowPolicy    interface { Scope(ctx context.Context, c auth.Caller, entity string) (query.Filter, error) }
type FieldPolicy  interface { Visibility(ctx context.Context, c auth.Caller, field string) Visibility } // Hidden|Masked|Visible
```

- `RowPolicy.Scope` возвращает фильтр, который движок **добавляет через И** к фильтру модели на каждом уровне
  (верх, `expand`, `any`/`none`/`count`, подсчёт). Обойти его из запроса нельзя: это не аргумент.
- Готовые реализации: `policy.ByRole(roles...)`, `policy.ByRoute(name, checker)` (как `PermissionManager`
  в api-nrk), `policy.OwnedBy("person_id")` («мои» — значение из `Caller`), `policy.All(…)`, `policy.Any(…)`.
- Проверка — до выполнения (`Validator`) и при формировании ответа (`Shaper` ещё раз отбрасывает скрытые поля —
  защита от ошибки в источнике).

## 7. Запись

```go
type Command interface {
    Name() string
    Title() string
    Description() string
    InputSchema() *jsonschema.Schema
    Destructive() bool
    Authorize(ctx context.Context, c auth.Caller, args json.RawMessage) error
    Preview(ctx context.Context, c auth.Caller, args json.RawMessage) (Preview, error) // summary, changes, versions
    Execute(ctx context.Context, c auth.Caller, args json.RawMessage, versions Versions) (any, error)
}

type ConfirmationGate interface { // оборачивает любую Command; сама команда о подтверждении не знает
    Handle(ctx context.Context, c auth.Caller, cmd Command, args json.RawMessage, consent string) (Outcome, error)
}
type PendingStore interface {
    Put(ctx context.Context, a Pending) error
    Get(ctx context.Context, id string) (Pending, error)
    Claim(ctx context.Context, id, challenge string) (Pending, error) // атомарно pending → executing
    Finish(ctx context.Context, id string, result []byte, failed bool) error
    UseJTI(ctx context.Context, jti string, until time.Time) (first bool, err error)
}
type ConsentVerifier interface { Verify(ctx context.Context, token string) (Consent, error) }
```

Реализации: `RedisPendingStore`, `MemoryPendingStore` (тесты); `JWKSConsentVerifier` (`signed`),
`ChallengeOnly` (`challenge`).

## 8. Два варианта сервера

| | `cmd/proxy` | `cmd/standalone` |
|---|---|---|
| Источник | `restsource` поверх `upstream` | `sqlsource` |
| Вход | `auth`: любая допустимая комбинация ([auth.md](auth.md)) | `auth`: клиент + человек |
| Права | `forward`/`on_behalf` — у системы, сервер проверяет только доступ к сущности; `service` — все политики обязательны | все политики обязательны |
| Команды | вызов API с `Idempotency-Key`, `If-Match` | транзакция, проверка версии |
| Ошибки | `upstream` → `apierr` (таблица [errors.md](errors.md#5-ответы-вышестоящей-системы-прокси)) | `apierr` |

Оба — одни и те же `schema`, `query`, `action`, `apierr`, `mcpadapter`. Различие — в сборке `fx`.

## 9. Что пишет команда системы

1. Описания сущностей: поля, связи, справочники, политики, лимиты.
2. Источник: для REST — отображение (какой эндпоинт, какие параметры понимает, как достать `total`, признак
   ошибки в 200); для SQL — таблицы и связи. Свой источник — реализовать интерфейсы и пройти `sourcetest`.
3. Политики, если готовых мало.
4. Команды: `Authorize`, `Preview`, `Execute`.
5. Настройки входа.

Всё остальное — схемы, проверка, справочники, план, пакеты, бюджет, курсоры, подтверждение, ошибки, журнал —
делает библиотека.

## 10. Тесты, обязательные для каждой системы

| Что | Как |
|---|---|
| источник честен к своим возможностям | `sourcetest.Run(t, src, fixtures)` |
| права на строки на каждом уровне | `policytest`: человек A не видит строк B ни в списке, ни в `expand`, ни в `any`, ни в `count`, ни в `aggregate` |
| скрытые поля нельзя выбрать, отфильтровать, сгруппировать, отсортировать | `policytest` |
| подтверждение | повтор, чужой `sub`, другие аргументы, истёкшее, параллельный `Claim`, изменённая запись |
| ошибки системы | таблица статусов прокси, вычистка `debug`/`trace` |
