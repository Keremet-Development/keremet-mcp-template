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
                         схема реестра │   права   │ справочники │   возможности   │  Source, Aggregator  │ бюджет, гриф
                                       ▼                                  источника     операторы в памяти
 action:  Command ─► Gate (prepare | verify consent ─► claim ─► execute)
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
| **I** — узкие интерфейсы | `Source` и `Aggregator` — отдельно, возможности — данными (`Capabilities`); REST-источник не обязан уметь подсчёты |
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
| `pkg/agentapi/action` | `Command`, `Typed[A]`, `Gate`, `Store` (Redis, память), `ConsentVerifier`, канонический JSON |
| `pkg/agentapi/caller` | `Caller`: клиент, человек, токен |
| `pkg/agentapi/auth` | стратегии клиента и человека, издатели JWT, `Guard`, проверка комбинаций |
| `pkg/agentapi/upstream` | HTTP-клиент к системе: стратегия входа, повторы, разбор ошибок, вычистка |
| `pkg/agentapi/apierr` | коды, причины, объект ошибки, кодирование в MCP, REST (RFC 9457), gRPC |
| `pkg/agentapi/mcpadapter` | инструменты `*_query` и команды из реестра в go-sdk MCP |
| `pkg/agentapi/setup` | все оси и режимы из переменных окружения |
| `cmd/server` | пример: прокси к API системы |
| `cmd/standalone` | пример: самостоятельный сервер со своей базой |

Библиотека от fx не зависит; модули fx — в `internal/` приложения (`internal/agent`, `internal/auth`,
`internal/mcpserver`). Режимы `AUTH_MODE` — частные случаи осей входа.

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
    Capabilities(entity string) Capabilities
    Fetch(ctx context.Context, c caller.Caller, r Request) (Page, error) // фильтр, поля, сортировка, страница
}
type Aggregator interface { // считает сам (SQL GROUP BY)
    CanAggregate(entity string, r AggregateRequest) bool
    Aggregate(ctx context.Context, c caller.Caller, r AggregateRequest) ([]Group, int64, error)
}

type Capabilities struct {
    Operators       map[expr.Op]bool             // что фильтрует сам; FilterFields — по каким полям
    FieldOps        map[string]map[expr.Op]bool  // точнее, поштучно (REST)
    Logic           bool                         // or, not
    RelationFilters bool                         // any/none/count на своей стороне (SQL EXISTS)
    Sort            bool                         // SortFields — по каким
    Keyset, Offset  bool                         // как листать
    Total           bool
    MaxLimit, MaxInList, MaxConcurrency int
}
```

**Планировщик** отдаёт источнику всё, что тот умеет (pushdown), остальное делает сам: фильтр, сортировку,
подсчёт в памяти — с лимитом строк (`MaxInMemoryRows`, по умолчанию 2000), иначе `UNSUPPORTED_BY_SOURCE`.

**Связи** — ключи родителей собираются в пакет (`Fetch` с `in`, частями по `MaxInList`), параллельно
до `MaxConcurrency`. N+1 нет ни у модели, ни в базе.

## 6. Права

```go
type AccessPolicy interface { CanQuery(ctx context.Context, c caller.Caller, entity string) (bool, error) }
type RowPolicy    interface { Scope(ctx context.Context, c caller.Caller, entity string) (expr.Node, error) }
type FieldPolicy  interface { Visibility(ctx context.Context, c caller.Caller, entity, field string) (Visibility, error) } // Visible|Masked|Hidden
```

- `RowPolicy.Scope` возвращает фильтр, который движок **добавляет через И** к фильтру модели на каждом уровне
  (верх, `expand`, `any`/`none`/`count`, подсчёт). Обойти его из запроса нельзя: это не аргумент.
- Готовые реализации: `policy.ByRole(roles...)`, `policy.ByPermission(name, checker)` (как `PermissionManager`
  в api-nrk), `policy.OwnedByUser("person_id")` («мои» — значение из `Caller`), `policy.InAttr`, `policy.UnlessRole`,
  `policy.AllOf`, `policy.AnyOf`, `policy.Rows`; поля — `policy.HiddenUnless`, `policy.MaskedUnless`.
- Проверка — до выполнения (`Validator`) и при формировании ответа (`Shaper` ещё раз отбрасывает скрытые поля —
  защита от ошибки в источнике).

## 7. Запись

```go
type Command interface {
    Spec() Spec // Name, Title, Description, InputSchema, Destructive
    Authorize(ctx context.Context, c caller.Caller, args json.RawMessage) error
    Preview(ctx context.Context, c caller.Caller, args json.RawMessage) (*Preview, error) // summary, changes, versions
    Execute(ctx context.Context, c caller.Caller, args json.RawMessage, versions map[string]string, key string) (any, error)
}
// Typed[A] — команда с аргументами-структурой: схема и разбор из типа.

type Gate struct { Store Store; Verifier ConsentVerifier; Audience string; Mode Mode; … } // сама команда о подтверждении не знает
func (g *Gate) Call(ctx, c, cmd, args, consent) (*Outcome, error)

type Store interface {
    Save(ctx context.Context, p *PendingAction, ttl time.Duration) error
    Get(ctx context.Context, actionID string) (*PendingAction, error)
    Claim(ctx context.Context, actionID string) (bool, error) // атомарно pending → executing
    Finish(ctx context.Context, actionID string, s State, result json.RawMessage, ttl time.Duration) error
    UseOnce(ctx context.Context, jti string, until time.Time) (bool, error)
}
type ConsentVerifier interface { Verify(ctx context.Context, c caller.Caller, token string) (*Consent, error) }
```

Реализации: `RedisStore`, `MemoryStore` (одна копия, тесты); `IssuerConsent` (подпись издателя), `SystemConsent`
(проверяет система). `key` в `Execute` — `action_id`: он уходит системе как `Idempotency-Key`. Ошибка
`ErrTargetChanged` или 412 системы — `TARGET_CHANGED` и новая подготовка.

## 8. Два варианта сервера

| | `cmd/server` | `cmd/standalone` |
|---|---|---|
| Источник | `restsource` поверх `upstream` | `sqlsource` |
| Вход | `auth`: любая допустимая комбинация ([auth.md](auth.md)) | `auth`: клиент + человек |
| Права | `forward`/`on_behalf` — у системы, сервер проверяет только доступ к сущности; `service` — все политики обязательны | все политики обязательны |
| Команды | вызов API с `Idempotency-Key`, версия в `If-Match` / `If-Unmodified-Since` | транзакция, `UPDATE … WHERE версия` |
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
