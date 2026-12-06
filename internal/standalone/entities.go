package standalone

import (
	"database/sql"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/policy"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sqlsource"
)

// Роли из JWT (ISSUER_0_ROLES). ПОМЕНЯЙТЕ под свои.
const (
	RoleHR    = "hr"
	RoleAdmin = "admin"
)

// NewRegistry — сущности и права. Права — данные описания: движок применяет их и в выборке, и в expand,
// и в фильтрах через связи, и в подсчётах.
func NewRegistry(db *sql.DB) (*schema.Registry, error) {
	src := sqlsource.New(db, sqlsource.Postgres)

	department := &schema.Entity{
		Name: "department", Tool: "departments_query", Title: "Ищет подразделения",
		Description: "Подразделения организации.",
		Key:         "id",
		Fields: []schema.Field{
			{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
			{Name: "name", Type: schema.String, Description: "Название.", Filterable: true, Searchable: true, Sortable: true, Groupable: true},
		},
		Relations: []schema.Relation{
			{Name: "employees", Target: "employee", Cardinality: schema.Many, LocalKey: "id", TargetKey: "department_id",
				Description: "Сотрудники подразделения."},
		},
		DefaultFields: []string{"id", "name"},
		DefaultSort:   []string{"name", "id"},
		Source:        src,
		Access:        policy.Authenticated(),
	}

	employee := &schema.Entity{
		Name: "employee", Tool: "employees_query", Title: "Ищет сотрудников",
		Description: "Сотрудники. Кадровая служба видит всех, остальные — только себя.",
		Examples: []schema.Example{
			{Question: "Сколько сотрудников в каждом подразделении?", Arguments: `{"aggregate":{"group_by":["department.name"],"metrics":{"count":true}}}`},
		},
		Key: "id",
		Fields: []schema.Field{
			{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true},
			{Name: "full_name", Type: schema.String, Description: "ФИО.", Filterable: true, Searchable: true, Sortable: true},
			{Name: "position", Type: schema.String, Description: "Должность.", Filterable: true, Groupable: true},
			{Name: "phone", Type: schema.String, Description: "Телефон.", Visibility: policy.MaskedUnless(RoleHR), Mask: policy.MaskMiddle(3)},
			{Name: "department_id", Type: schema.Integer, Filterable: true, Groupable: true},
			{Name: "hired_on", Type: schema.Date, Description: "Дата приёма.", Filterable: true, Sortable: true, Groupable: true},
			{Name: "updated_at", Type: schema.DateTime, Sortable: true},
		},
		Relations: []schema.Relation{
			{Name: "department", Target: "department", Cardinality: schema.One, LocalKey: "department_id", TargetKey: "id",
				Description: "Подразделение."},
		},
		DefaultFields:  []string{"id", "full_name", "position"},
		DefaultSort:    []string{"full_name", "id"},
		Source:         src,
		Access:         policy.Authenticated(),
		Rows:           policy.UnlessRole(policy.OwnedByUser("id"), RoleHR, RoleAdmin),
		Classification: schema.Internal,
	}

	src.Map(department, "departments", nil).Map(employee, "employees", nil)
	reg := schema.NewRegistry().Add(department, employee)
	return reg, reg.Validate()
}
