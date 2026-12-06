package sqlsource_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/sqlsource"
)

// capture запоминает запрос и не ходит в базу.
type capture struct {
	q    string
	args []any
}

func (c *capture) QueryContext(_ context.Context, q string, args ...any) (*sql.Rows, error) {
	c.q, c.args = q, args
	return nil, errors.New("stop")
}

func TestSQLText(t *testing.T) {
	ent := &schema.Entity{Name: "item", Key: "id", Fields: []schema.Field{
		{Name: "id", Type: schema.Integer}, {Name: "name", Type: schema.String}, {Name: "score", Type: schema.Number},
		{Name: "owner_id", Type: schema.Integer},
	}}
	owner := &schema.Entity{Name: "owner", Key: "id", Fields: []schema.Field{{Name: "id", Type: schema.Integer}, {Name: "city", Type: schema.String}}}
	for _, c := range []struct {
		d    sqlsource.Dialect
		want []string
	}{
		{sqlsource.Postgres, []string{
			`SELECT t0."id" AS "id", t0."full_name" AS "name" FROM "app"."items" t0 WHERE`,
			`NOT (t0."score" IS NOT NULL AND t0."score" = $1)`,
			`REPLACE(LOWER(TRIM(t0."full_name")), 'ё', 'е') LIKE $2 ESCAPE '!'`,
			`EXISTS (SELECT 1 FROM "owners" t1 WHERE t1."id" = t0."owner_id" AND (t1."city" IS NOT NULL AND t1."city" = $3))`,
			`((t0."score" < $4 OR t0."score" IS NULL)) OR (t0."score" = $5 AND (t0."id" > $6 OR t0."id" IS NULL))`,
			`ORDER BY (t0."score" IS NULL), t0."score" DESC, (t0."id" IS NULL), t0."id" LIMIT 11`,
		}},
		{sqlsource.MySQL, []string{"`app`.`items` t0", "LIKE ? ESCAPE '!'", "t1.`id` = t0.`owner_id`"}},
	} {
		db := &capture{}
		src := sqlsource.New(db, c.d).Map(ent, "app.items", sqlsource.Columns{"name": "full_name"}).Map(owner, "owners", nil)
		_, _ = src.Fetch(context.Background(), caller.Caller{}, source.Request{
			Entity: "item", Fields: []string{"id", "name"}, Limit: 10,
			Filter: expr.And{
				expr.Not{Node: expr.Cmp{Field: "score", Op: expr.Eq, Value: 5.0}},
				expr.Cmp{Field: "name", Op: expr.Contains, Value: "50%_Ёлка"},
				expr.Rel{Target: "owner", LocalKey: "owner_id", TargetKey: "id", Quant: expr.Any,
					Filter: expr.Cmp{Field: "city", Op: expr.Eq, Value: "Бишкек"}},
			},
			Sort:  []source.SortKey{{Field: "score", Desc: true}, {Field: "id"}},
			After: []any{4.0, int64(7)},
		})
		for _, w := range c.want {
			if !strings.Contains(db.q, w) {
				t.Errorf("%s: нет %q в\n%s", c.d.Name(), w, db.q)
			}
		}
		if c.d == sqlsource.Postgres && db.args[1] != "%50!%!_елка%" {
			t.Errorf("шаблон LIKE: %q", db.args[1])
		}
	}
}
