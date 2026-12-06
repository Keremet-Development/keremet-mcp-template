// Package standalone — самостоятельный сервер: свои данные в Postgres, свои права (policy) на сущностях,
// команды в транзакции со сверкой версии. Вход — JWT доверенного издателя (USER_AUTH=jwt).
//
// ЗАГЛУШКА: сотрудники и подразделения — пример. Замените таблицы, сущности и права своими.
package standalone

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // драйвер "pgx" для database/sql
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/agent"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
)

// Module даёт базу, реестр сущностей и команду employee_transfer.
var Module = fx.Module("standalone",
	fx.Provide(OpenDB, NewRegistry, agent.AsCommand(NewEmployeeTransfer)),
)

//go:embed schema.sql
var schemaSQL string

// OpenDB подключается к DATABASE_URL и применяет schema.sql.
func OpenDB(lc fx.Lifecycle, cfg *config.Config) (*sql.DB, error) {
	db, err := sql.Open("pgx", cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if err := db.PingContext(ctx); err != nil {
				return fmt.Errorf("база недоступна: %w", err)
			}
			if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
				return fmt.Errorf("schema.sql: %w", err)
			}
			return nil
		},
		OnStop: func(context.Context) error { return db.Close() },
	})
	return db, nil
}
