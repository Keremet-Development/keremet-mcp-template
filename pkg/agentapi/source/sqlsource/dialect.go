package sqlsource

import (
	"fmt"
	"strings"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
)

// Dialect — различия SQL баз. Свою базу подключают реализацией этого интерфейса.
type Dialect interface {
	Name() string
	// Quote — имя таблицы или столбца в кавычках; "schema.table" — по частям.
	Quote(ident string) string
	// Placeholder — параметр номер n (с 1).
	Placeholder(n int) string
	// Concat — склейка строк.
	Concat(parts ...string) string
	// DateTrunc — начало периода (дата), в которое попадает значение.
	DateTrunc(b source.Bucket, col string) string
}

// fold — как expr.Fold: без регистра и пробелов по краям, ё = е. Нужна локаль базы с кириллицей
// (у Postgres — не C/POSIX, иначе lower() не трогает кириллицу).
func fold(col string) string {
	return fmt.Sprintf("REPLACE(LOWER(TRIM(%s)), 'ё', 'е')", col)
}

func quoteParts(ident, q string) string {
	parts := strings.Split(ident, ".")
	for i, p := range parts {
		parts[i] = q + strings.ReplaceAll(p, q, q+q) + q
	}
	return strings.Join(parts, ".")
}

// Postgres — PostgreSQL (pgx через database/sql, lib/pq).
var Postgres Dialect = postgres{}

type postgres struct{}

func (postgres) Name() string                  { return "postgres" }
func (postgres) Quote(ident string) string     { return quoteParts(ident, `"`) }
func (postgres) Placeholder(n int) string      { return fmt.Sprintf("$%d", n) }
func (postgres) Concat(parts ...string) string { return "(" + strings.Join(parts, " || ") + ")" }
func (postgres) DateTrunc(b source.Bucket, col string) string {
	return fmt.Sprintf("CAST(DATE_TRUNC('%s', %s) AS DATE)", b, col)
}

// MySQL — MySQL 8 и MariaDB (go-sql-driver/mysql, лучше с parseTime=true).
var MySQL Dialect = mysql{}

type mysql struct{}

func (mysql) Name() string                  { return "mysql" }
func (mysql) Quote(ident string) string     { return quoteParts(ident, "`") }
func (mysql) Placeholder(int) string        { return "?" }
func (mysql) Concat(parts ...string) string { return "CONCAT(" + strings.Join(parts, ", ") + ")" }
func (mysql) DateTrunc(b source.Bucket, col string) string {
	switch b {
	case source.Day:
		return fmt.Sprintf("DATE(%s)", col)
	case source.Week: // ISO: с понедельника
		return fmt.Sprintf("DATE_SUB(DATE(%s), INTERVAL WEEKDAY(%s) DAY)", col, col)
	case source.Month:
		return fmt.Sprintf("DATE_SUB(DATE(%s), INTERVAL DAYOFMONTH(%s) - 1 DAY)", col, col)
	case source.Quarter:
		return fmt.Sprintf("MAKEDATE(YEAR(%s), 1) + INTERVAL (QUARTER(%s) - 1) QUARTER", col, col)
	}
	return fmt.Sprintf("MAKEDATE(YEAR(%s), 1)", col)
}
