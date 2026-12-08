# MCP Template — шаблон MCP-сервера на Go

> Часть [ИИ-платформы](https://git.infocom.lan/kyzmat-ai/deploy): общая схема, стенд и список репозиториев — в deploy.
>
> **Как сделать MCP-сервер для платформы** — вход, инструменты, гриф, файлы, подключение в консоли: [GUIDE.md](GUIDE.md).
> **Agent API** — спецификация чтения и записи данных агентами: [docs/agent-api](docs/agent-api/README.md).

Заготовка для команд, которые подключают свою систему к AI Gateway. Агент ходит в сервер по **MCP Streamable HTTP**
(2025-06-18). Данные отдаются не набором `get_x`/`list_x`, а инструментами `<сущность>_query` из описания сущностей:
нужные поля, связи, фильтры по названиям, подсчёты — **одним вызовом**. Запись — командами с подтверждением человека.

Внутри: go-sdk MCP, uber fx (у каждого пакета свой `fx.Module`), slog, Prometheus. Библиотека — `pkg/agentapi`.

## Два вида сервера

| | Прокси (`cmd/server`) | Самостоятельный (`cmd/standalone`) |
|---|---|---|
| Данные | API другой системы (`SYSTEM_URL`) | своя база Postgres (`DATABASE_URL`) |
| Источник | `restsource`: что не умеет API — досчитывает движок | `sqlsource`: фильтры, связи, подсчёты — в SQL |
| Права | проверяет система по токену человека | в описаниях сущностей (`policy`) |
| Вход человека | сквозной токен системы или JWT издателя | JWT издателя (`USER_AUTH=jwt`) |
| Пример | `internal/example`: `items_query`, `item_archive` | `internal/standalone`: `employees_query`, `departments_query`, `employee_transfer` |

## Что где лежит

| Путь | Что это |
|---|---|
| `pkg/agentapi` | библиотека: `schema`, `query` (движок), `source/{memsource,restsource,sqlsource}`, `policy`, `auth`, `action`, `upstream`, `apierr`, `mcpadapter`, `setup` |
| `internal/app` | сборка: `Proxy` и `Standalone` |
| `internal/config` | настройки сервера; настройки Agent API — `pkg/agentapi/setup` |
| `internal/system` | клиент API системы и `GET /me` — **заглушка** |
| `internal/example` | сущности и команда прокси — **заглушка** |
| `internal/standalone` | база, сущности, права и команда самостоятельного сервера — **заглушка** |
| `internal/agent` | движок, шлюз подтверждений, проверка настроек при запуске |
| `internal/auth` | вход (`auth.Guard`) из настроек |
| `internal/mcpserver` | MCP-сервер, обработчик, метрики и журнал |
| `internal/tools` | свои инструменты вне сущностей: `whoami` |
| `internal/httpserver`, `internal/metrics`, `internal/logger` | порты, пробы, `/metrics`, журнал |

Первым делом:

1. Название и `instructions` — `internal/mcpserver/server.go`.
2. Прокси: сущности своей системы вместо `internal/example`, `GET /me` — `internal/system`.
   Самостоятельный: таблицы, сущности и права вместо `internal/standalone`. Ненужный вид удалите.
3. Как описать сущность и команду — [docs/agent-api](docs/agent-api/README.md) и скилл `.claude/skills/agent-api`.

## Запуск

Go на машине не нужен: `./go.sh` запускает Go в Docker.

```bash
./go.sh test -race ./...   # тесты; с AGENTAPI_TEST_PG_DSN, _MYSQL_DSN, _REDIS_ADDR — и на настоящих базах
./go.sh vet ./...

cp .env.example .env
docker build -t my-mcp .                                  # прокси
docker build --build-arg CMD=standalone -t my-mcp-db .    # самостоятельный
docker run --rm --env-file .env -p 8080:8080 -p 9090:9090 my-mcp
```

## Настройки

Сервер:

| Переменная | По умолчанию | Что это |
|---|---|---|
| `ADDR` | `:8080` | MCP и пробы |
| `MCP_PATH` | `/mcp` | путь MCP-эндпоинта |
| `METRICS_ADDR` | `:9090` | `/metrics`; пусто — не отдавать |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `SHUTDOWN_TIMEOUT` | `20s` | ожидание текущих запросов при остановке |
| `DATABASE_URL` | — | база самостоятельного сервера |
| `ENV` | — | `production` включает строгие проверки |

Вход — по осям ([auth.md](docs/agent-api/auth.md)) или сокращением `AUTH_MODE`:

| Переменная | Значения | Что это |
|---|---|---|
| `AUTH_MODE` | `user_token`, `service_token`, `none` | сокращение для трёх осей ниже, как в консоли платформы |
| `CLIENT_AUTH` | `none`, `static`, `multi` | ключ платформы: `PLATFORM_KEY` (или `SERVICE_TOKEN`); `multi` — `PLATFORM_N_KEY`, `PLATFORM_N_NAME` |
| `REQUIRE_PLATFORM_KEY` | `false` | в `user_token`: токен человека — только вместе с `X-Platform-Key` |
| `USER_AUTH` | `none`, `passthrough`, `jwt` | человек: сквозной токен системы или JWT доверенного издателя |
| `PASSTHROUGH_VERIFY` | `me` | `me` — `GET /me` (кэш минута), `exp` — только срок, `none` |
| `ISSUER_N_*` | — | издатель JWT: `ISS`, `NAME`, `JWKS_URL` или `PUBLIC_KEY`, `AUDIENCE`, `ALGS`, `SUBJECT_CLAIM`, `ROLES` (`kyzmat` или `claim:<путь>`), `ALLOWED_ROLES`, `CONSENT` |
| `SYSTEM_ID`, `ALLOWED_ROLES` | — | для `ROLES=kyzmat`: id системы в Infocom ID и допущенные роли |
| `KYZMAT_SUPER_R_ID` | — | для `ROLES=kyzmat`: id суперроли Kyzmat AI (`role` в токене, например `2`): читает всё без проверки `roles`, команды — только `Spec.Super` |
| `USER_MODE` | — | `linked` — человек ищется в системе по ПИН из JWT |
| `UPSTREAM_AUTH` | `none`, `forward`, `service`, `on_behalf` | как прокси ходит в систему |
| `SYSTEM_URL`, `SYSTEM_TOKEN`, `SYSTEM_TIMEOUT` | —, —, `15s` | API системы, ключ сервера к ней, ожидание |
| `ACTING_USER_HEADER` | — | для `on_behalf`: заголовок с id человека |
| `ALLOW_INSECURE_AUTH` | `false` | разрешить опасное сочетание — только для разработки |

Опасные сочетания (чужой JWT пересылается в систему, непроверенный токен со служебными правами, вход без ключа
и без человека) — сервер не стартует.

Запись и ответы:

| Переменная | По умолчанию | Что это |
|---|---|---|
| `CONFIRMATION` | `signed` | `signed` — согласие подписывает чат; `challenge` — одноразовый код (разработка); `disabled` |
| `SERVER_AUDIENCE` | — | `aud` согласий — имя этого сервера |
| `CONSENT_VERIFY` | `issuer` | `issuer` — подпись издателя с `ISSUER_N_CONSENT=true`; `system` — `POST {SYSTEM_URL}/consents/verify` |
| `REDIS_URL` | — | ожидающие действия; без него — память (одна копия, только разработка) |
| `ALLOW_INSECURE_CONFIRMATION` | `false` | `challenge` в production |
| `CURSOR_SECRET` | — | подпись курсоров, 32+ символа, общий для всех копий; в production обязателен |
| `RESPONSE_BUDGET` | — | предел ответа инструмента в символах |

## Проверки и метрики

`/healthz` — процесс жив; `/readyz` — запущен и не останавливается.

| Метрика | Что это |
|---|---|
| `mcp_tool_calls_total{tool,status}`, `mcp_tool_call_duration_seconds` | все вызовы |
| `agentapi_tool_calls_total{tool,status,reason}`, `agentapi_tool_call_duration_seconds` | `*_query` и команды |
| `agentapi_query_rows` | записей в ответе |

В журнал аргументы и ответы не пишутся — только инструмент, форма запроса, исход, время, id человека и клиента.

## Тесты

| Тест | Что проверяет |
|---|---|
| `internal/app` | прокси целиком с поддельной системой: список, `whoami`, `items_query`, `item_archive` (подготовка → код → однократное выполнение с `Idempotency-Key`), платформа без человека, 401; граф самостоятельного сервера |
| `internal/standalone` | Postgres: права строк, маска поля, подсчёт по связи, фильтр через связь, перевод с `TARGET_CHANGED` |
| `pkg/agentapi/...` | движок, источники (одинаковые ответы memsource / Postgres / MySQL), вход, подтверждение (память и Redis), ошибки системы |
