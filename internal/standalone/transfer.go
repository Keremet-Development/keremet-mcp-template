package standalone

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

type transferArgs struct {
	EmployeeID   int64 `json:"employee_id" jsonschema:"номер сотрудника"`
	DepartmentID int64 `json:"department_id" jsonschema:"номер подразделения, куда перевести"`
}

// NewEmployeeTransfer — команда «перевести сотрудника в другое подразделение».
//
// Права — здесь (самостоятельный сервер сам себе система): только кадровая служба. Execute — одна транзакция:
// UPDATE … WHERE updated_at = версия из Preview; 0 строк — запись изменили, ErrTargetChanged, и человек
// подтвердит заново по свежим данным. Ровно один раз обеспечивает шлюз (хранилище действий).
func NewEmployeeTransfer(db *sql.DB) action.Command {
	return &action.Typed[transferArgs]{
		Def: action.Spec{
			Name:  "employee_transfer",
			Title: "Переводит сотрудника в другое подразделение",
			Description: "Перевести сотрудника в другое подразделение. Изменяет данные: сначала вернёт, что произойдёт, " +
				"и выполнится только после подтверждения человека. Номера — из employees_query и departments_query.",
		},
		AuthorizeFn: func(_ context.Context, c caller.Caller, _ transferArgs) error {
			if !c.HasRole(RoleHR) {
				return apierr.New(apierr.PermissionDenied, apierr.ReasonRoleNotAllowed, "Переводить сотрудников может только кадровая служба.").
					WithRetry(false, 0)
			}
			return nil
		},
		PreviewFn: func(ctx context.Context, _ caller.Caller, a transferArgs) (*action.Preview, error) {
			var name, from, to string
			var fromID sql.NullInt64
			var updated time.Time
			err := db.QueryRowContext(ctx, `SELECT e.full_name, e.department_id, coalesce(d.name, ''), e.updated_at
				FROM employees e LEFT JOIN departments d ON d.id = e.department_id WHERE e.id = $1`, a.EmployeeID).
				Scan(&name, &fromID, &from, &updated)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, apierr.New(apierr.NotFound, apierr.ReasonValueNotFound, "Сотрудник не найден.").WithRetry(false, 0)
			}
			if err != nil {
				return nil, err
			}
			if fromID.Valid && fromID.Int64 == a.DepartmentID {
				return nil, apierr.New(apierr.FailedPrecondition, apierr.ReasonInvalidValue, "Сотрудник уже в этом подразделении.").WithRetry(false, 0)
			}
			err = db.QueryRowContext(ctx, `SELECT name FROM departments WHERE id = $1`, a.DepartmentID).Scan(&to)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, apierr.New(apierr.NotFound, apierr.ReasonValueNotFound, "Подразделение не найдено.").WithRetry(false, 0)
			}
			if err != nil {
				return nil, err
			}
			id := strconv.FormatInt(a.EmployeeID, 10)
			return &action.Preview{
				Summary:  "Перевести " + action.Quote(name) + " из " + action.Quote(from) + " в " + action.Quote(to) + ".",
				Changes:  []action.Change{{Entity: "employee", ID: a.EmployeeID, Field: "department", From: from, To: to}},
				Affected: 1,
				Versions: map[string]string{id: updated.UTC().Format(time.RFC3339Nano)},
			}, nil
		},
		ExecuteFn: func(ctx context.Context, _ caller.Caller, a transferArgs, versions map[string]string, _ string) (any, error) {
			version, err := time.Parse(time.RFC3339Nano, versions[strconv.FormatInt(a.EmployeeID, 10)])
			if err != nil {
				return nil, action.ErrTargetChanged
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			defer func() { _ = tx.Rollback() }()
			res, err := tx.ExecContext(ctx, `UPDATE employees SET department_id = $1, updated_at = now()
				WHERE id = $2 AND updated_at = $3`, a.DepartmentID, a.EmployeeID, version)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil, action.ErrTargetChanged
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return map[string]any{"employee_id": a.EmployeeID, "department_id": a.DepartmentID}, nil
		},
	}
}
