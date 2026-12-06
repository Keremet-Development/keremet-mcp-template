package standalone

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"go.uber.org/fx/fxtest"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/config"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
)

// Тест на настоящем Postgres: AGENTAPI_TEST_PG_DSN (иначе пропускается).
func TestStandalone(t *testing.T) {
	dsn := os.Getenv("AGENTAPI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("AGENTAPI_TEST_PG_DSN не задан")
	}
	ctx := context.Background()
	lc := fxtest.NewLifecycle(t)
	db, err := OpenDB(lc, &config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE IF EXISTS employees; DROP TABLE IF EXISTS departments`); err != nil {
		t.Fatal(err)
	}
	lc.RequireStart()
	t.Cleanup(lc.RequireStop)
	if _, err := db.Exec(`INSERT INTO departments VALUES (1, 'Бухгалтерия'), (2, 'Кадры');
		INSERT INTO employees (id, full_name, position, phone, department_id, hired_on) VALUES
		(10, 'Иванов Иван', 'бухгалтер', '+996555123456', 1, '2020-01-15'),
		(11, 'Петрова Анна', 'бухгалтер', '+996555654321', 1, '2021-03-01'),
		(12, 'Сидоров Пётр', 'кадровик', '+996700111222', 2, '2019-06-10')`); err != nil {
		t.Fatal(err)
	}

	reg, err := NewRegistry(db)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := query.NewEngine(reg, []byte("test-secret-test-secret-test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	hr := caller.Caller{User: &caller.User{ID: "12", Roles: []string{RoleHR}}}
	staff := caller.Caller{User: &caller.User{ID: "10", Roles: []string{"user"}}}

	q := func(c caller.Caller, entity, args string) string {
		t.Helper()
		res, err := eng.Query(ctx, c, entity, []byte(args))
		if err != nil {
			t.Fatalf("%s %s: %v", entity, args, err)
		}
		b, _ := json.Marshal(res.Body)
		return string(b)
	}

	// Кадры видят всех и телефоны целиком; сотрудник — только себя, телефон маскирован.
	if out := q(hr, "employee", `{"fields":["full_name","phone"]}`); !strings.Contains(out, "Петрова") || !strings.Contains(out, "+996555654321") {
		t.Fatalf("hr: %s", out)
	}
	out := q(staff, "employee", `{"fields":["full_name","phone"]}`)
	if strings.Contains(out, "Петрова") || !strings.Contains(out, "Иванов") || strings.Contains(out, "+996555123456") {
		t.Fatalf("сотрудник: %s", out)
	}
	// Связи и подсчёты — в базе одним запросом.
	if out := q(hr, "employee", `{"aggregate":{"group_by":["department.name"],"metrics":{"count":true}}}`); !strings.Contains(out, "Бухгалтерия") {
		t.Fatalf("aggregate: %s", out)
	}
	if out := q(hr, "department", `{"filter":{"employees":{"any":{"position":"кадровик"}}},"fields":["name"]}`); !strings.Contains(out, "Кадры") || strings.Contains(out, "Бухгалтерия") {
		t.Fatalf("фильтр через связь: %s", out)
	}

	cmd := NewEmployeeTransfer(db)
	args := json.RawMessage(`{"employee_id":10,"department_id":2}`)
	if err := cmd.Authorize(ctx, staff, args); apierr.As(err).Reason != apierr.ReasonRoleNotAllowed {
		t.Fatalf("сотрудник переводит: %v", err)
	}
	p, err := cmd.Preview(ctx, hr, args)
	if err != nil || !strings.Contains(p.Summary, "«Бухгалтерия» в «Кадры»") {
		t.Fatalf("preview: %+v %v", p, err)
	}
	// Запись изменили после подготовки — TARGET_CHANGED.
	if _, err := db.Exec(`UPDATE employees SET position = 'главный бухгалтер', updated_at = now() WHERE id = 10`); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Execute(ctx, hr, args, p.Versions, "act_1"); !errors.Is(err, action.ErrTargetChanged) {
		t.Fatalf("ожидали ErrTargetChanged: %v", err)
	}
	p, _ = cmd.Preview(ctx, hr, args)
	if _, err := cmd.Execute(ctx, hr, args, p.Versions, "act_2"); err != nil {
		t.Fatal(err)
	}
	var dep int
	_ = db.QueryRow(`SELECT department_id FROM employees WHERE id = 10`).Scan(&dep)
	if dep != 2 {
		t.Fatalf("department_id = %d", dep)
	}
}
