---
name: agent-api
description: Как подключить данные и действия системы к агентам через MCP-сервер на библиотеке pkg/agentapi (шаблон kyzmat-ai/mcp-template) — сущности *_query вместо get_x/list_x, команды записи с подтверждением человека, вход, ошибки. Использовать, когда нужно добавить или поменять сущность, связь, справочник, права, команду, источник (REST, SQL), режим входа или разобрать ошибку агента в таком сервере; а также когда в MCP-сервере появляется инструмент «получить одну запись» или «список» — признак N+1.
---

# Agent API: сущности и команды для агентов

Спецификация — `docs/agent-api/` (query, actions, errors, auth, architecture). Код библиотеки — `pkg/agentapi`.
Здесь — как делать работу, по шагам. Документы и комментарии — по-русски, коротко, таблицами.

## Правила

| Правило | Почему |
|---|---|
| Данные — сущностью (`schema.Entity`), не инструментом `get_x`/`list_x` | движок сам даёт поля, `expand`, фильтры по названиям и через связи, подсчёты, `ids` — модель отвечает **одним** вызовом |
| Права — в описании (`Access`, `Rows`, `Field.Visibility`), не в коде инструмента | движок применит их везде: выборка, expand, фильтры через связи, сортировка, подсчёты |
| Запись — только командой (`action.Typed`) | подготовка → согласие человека → ровно одно выполнение; сама команда о подтверждении не знает |
| Справочники — `Dictionary` (`schema.Values` или `schema.Cached`) | модель пишет «в архиве», движок находит код; неоднозначность — ошибка с кандидатами |
| Ошибки — `apierr.New(code, reason, message)` | одинаковые коды, `retryable` и подсказки модели; у прокси ошибки системы разбирает `upstream` |
| Размер `tools/list` — в пределах `toolsize` на каждом языке (`*_query` ≤ 5000, сервер ≤ 50000, цель 40000 символов) | описания уходят модели в каждом запросе: большой сервер ломает всех агентов; связи — только нужные, больше ~10 сущностей — разбить сервер |
| Тексты для модели — на ru, ky, en: русский в коде, переводы в `internal/texts/{ky,en}.json` по русскому тексту | инструменты отдаются на языке человека (`Accept-Language`); `TestToolsInEveryLanguage` ловит текст без перевода |
| Не править ядро ради одной системы | новое поведение — новая реализация интерфейса (`Source`, `AccessPolicy`, `ConsentVerifier`…) |
| Go — только через `./go.sh` | Go на машине не ставим |

## Где что менять

| Задача | Файл |
|---|---|
| Сущности и команды прокси | `internal/example` (замените своим пакетом) |
| Сущности, права, команды самостоятельного сервера | `internal/standalone` |
| `GET /me` для сквозного токена | `internal/system/client.go` |
| Название и `instructions` сервера | `internal/mcpserver/server.go` |
| Свой инструмент вне сущностей | `internal/tools` (как `whoami`) |
| Подключить новый пакет | одна строка в `internal/app/app.go` |
| Настройки | переменные окружения, `pkg/agentapi/setup` (список — README) |

## Новая сущность

```go
item := &schema.Entity{
	Name: "item", Tool: "items_query", Title: "Ищет записи",
	Description: "Записи системы: что это, синонимы, что видно человеку.",
	Examples:    []schema.Example{{Question: "Сколько действующих?", Arguments: `{"filter":{"status":"действует"},"aggregate":{"metrics":{"count":true}}}`}},
	Key:         "id",
	Fields: []schema.Field{
		{Name: "id", Type: schema.String, Filterable: true, Sortable: true},
		{Name: "title", Type: schema.String, Filterable: true, Searchable: true, Sortable: true},
		{Name: "status", Type: schema.Enum, Filterable: true, Groupable: true, Dictionary: itemStatus},
	},
	Relations:     []schema.Relation{{Name: "owner", Target: "person", Cardinality: schema.One, LocalKey: "owner_id", TargetKey: "id"}},
	DefaultFields: []string{"id", "title", "status"},
	DefaultSort:   []string{"-updated_at", "id"}, // последний ключ — уникальный: стабильные страницы
	Access:        policy.Authenticated(),
	Rows:          policy.UnlessRole(policy.OwnedByUser("owner_id"), "admin"),
}
```

Чек-лист:

1. `Key` уникален, `DefaultSort` заканчивается ключом.
2. Флаги полей честные: `Groupable` — только у полей с небольшим числом значений; `Searchable` — у текста.
3. Поля, по которым группируют через связь (`department.name`), — `Groupable` у целевой сущности.
4. Личные данные — `Visibility: policy.MaskedUnless(...)` + `Mask`, или `HiddenUnless`; гриф — `Classification`.
5. Без человека (`USER_AUTH=none`) видны только сущности с `Public: true` — иначе сервер не стартует.
6. `reg.Validate()` при сборке — ошибка описания останавливает запуск.

## Источник

| Источник | Как связать | Что важно |
|---|---|---|
| REST (прокси) | `restsource.New(sys.Client).Map(e, restsource.Endpoint{...})` | объявляйте только то, что эндпоинт **правда** понимает: `Filters` (поле + оператор + параметр), `Sort`, `Paging`, `Items`, `Total`. Остальное движок досчитает в памяти до `MaxInMemoryRows` |
| SQL (свой) | `sqlsource.New(db, sqlsource.Postgres).Map(e, "table", sqlsource.Columns{...})` | фильтры, связи (`EXISTS`), keyset, `GROUP BY` — в базе. Связи — только между таблицами одной базы |
| Память | `memsource` | тесты и маленькие справочники |
| Свой | реализовать `source.Source` (+ `Aggregator`) | пройти `source/sourcetest` |

REST без `Paging` и с большим списком даёт «записей больше …» — добавьте `Offset`/`Page`.

## Новая команда

```go
func NewItemArchive(sys *system.Client) action.Command {
	return &action.Typed[archiveArgs]{
		Def: action.Spec{Name: "item_archive", Title: "Переносит запись в архив",
			Description: "Перенести запись в архив. Сначала вернёт, что произойдёт; выполнится после подтверждения человека."},
		AuthorizeFn: ..., // права на конкретные записи (самостоятельный сервер); у прокси права проверит система
		PreviewFn: func(ctx context.Context, c caller.Caller, a archiveArgs) (*action.Preview, error) {
			// прочитать, НИЧЕГО не менять; Summary — текст сервера, текст модели только через action.Quote
			return &action.Preview{Summary: "...", Changes: ..., Affected: 1, Versions: map[string]string{id: updatedAt}}, nil
		},
		ExecuteFn: func(ctx context.Context, c caller.Caller, a archiveArgs, versions map[string]string, key string) (any, error) {
			// прокси: upstream.Request{Write: true, IdempotencyKey: key}, версия в If-Match/If-Unmodified-Since
			// свой: транзакция, UPDATE … WHERE version = $v; 0 строк → action.ErrTargetChanged
		},
	}
}
```

Суперроли Kyzmat AI (`KYZMAT_SUPER_R_ID`, `c.IsSuper()`) команда по умолчанию не видна и не вызывается: она
только читает. Открыть — `Spec{…, Super: true}`, и только если об этом попросили ответственные лица системы.

Подключение: `fx.Provide(agent.AsCommand(NewItemArchive))`. Шлюз сам добавит `confirmation_code` или
`_meta["kg.infocom/consent"]`, аннотации и журнал.

| Режим `CONFIRMATION` | Когда |
|---|---|
| `signed` | production: согласие подписывает чат (`ISSUER_N_CONSENT=true`, `SERVER_AUDIENCE`) или проверяет система (`CONSENT_VERIFY=system`) |
| `challenge` | разработка и тесты: одноразовый код в ответе подготовки |
| `disabled` | команд нет |

В production с командами нужны `REDIS_URL` и `CURSOR_SECRET`.

## Вход

| Сервер | Типичная настройка |
|---|---|
| Прокси, система сама проверяет токен | `AUTH_MODE=user_token`, `PLATFORM_KEY`, `REQUIRE_PLATFORM_KEY=true` |
| Прокси, JWT другого издателя | `USER_AUTH=jwt`, `ISSUER_0_*`, `UPSTREAM_AUTH=on_behalf` или `service`, `SYSTEM_TOKEN` |
| Самостоятельный | `CLIENT_AUTH=static`, `USER_AUTH=jwt`, `ISSUER_0_*` |
| Kyzmat AI | `ISSUER_0_ROLES=kyzmat`, `SYSTEM_ID`, `ALLOWED_ROLES`, `KYZMAT_SUPER_R_ID`, `USER_MODE=linked` |

Запрещено (сервер не стартует): `jwt` + `forward` (чужой токен утекает в систему), `passthrough` + `service`/`on_behalf`,
без ключа клиента и без человека с правами сервера.

## Проверка

```bash
./go.sh vet ./...
./go.sh test -race ./...
# на настоящих базах: AGENTAPI_TEST_PG_DSN, AGENTAPI_TEST_MYSQL_DSN, AGENTAPI_TEST_REDIS_ADDR (go.sh их передаёт)
```

| Что проверить тестом | Пример |
|---|---|
| Сущность целиком через MCP | `internal/app/app_test.go` |
| Размер и переводы описаний инструментов | `TestToolsInEveryLanguage` в `internal/app/app_test.go` (`-v` — таблица) |
| Права строк, маски, подсчёты, фильтры через связи | `internal/standalone/standalone_test.go` |
| Команда: подготовка ничего не меняет, повтор с тем же кодом не выполняет второй раз, `TARGET_CHANGED` | оба файла выше |
| Свой источник | `source/sourcetest` |

## Частые ошибки

| Симптом | Причина |
|---|---|
| `FIELD_NOT_GROUPABLE` у `связь.поле` | нет `Groupable` у поля целевой сущности |
| `UNSUPPORTED_BY_SOURCE` / «записей больше …» | источник не листает или не фильтрует, а данных больше `MaxInMemoryRows` |
| `нет перевода: ky: …` в тесте | поменяли русский текст в коде — поменяйте ключ в `internal/texts/ky.json` и `en.json` |
| Предупреждение «схема инструмента слишком большая» при старте | реестр не уложился в 5000 символов на `*_query`: убрать лишние связи и поля или разбить сервер |
| Пустые списки инструментов у человека | `Caller.Denied` (роль не допущена) — смотрите `ALLOWED_ROLES` |
| `DISCOVERY_ONLY` | пришёл только ключ платформы без человека: список можно, вызовы нет |
| Команда выполнилась «без согласия» | `CONFIRMATION=challenge` в production — используйте `signed` |
