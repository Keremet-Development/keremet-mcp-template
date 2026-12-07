// Package example — сущности и команды прокси на примере «записей» (items) системы.
//
// ЗАГЛУШКА: адреса и поля придуманы. Замените их на сущности своей системы: одна сущность — одно описание
// полей и связей (schema.Entity) и одна строка restsource.Map с тем, что понимает эндпоинт списка.
// Остальное (фильтры, которых API не умеет, expand, aggregate) движок досчитает сам.
package example

import (
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/agent"
	"git.infocom.lan/kyzmat-ai/mcp-template/internal/system"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/restsource"
)

// Module даёт реестр сущностей и команду item_archive.
var Module = fx.Module("example",
	fx.Provide(NewRegistry, agent.AsCommand(NewItemArchive)),
)

// Статусы записи: код системы → подписи. Модель пишет «в архиве» — движок сам найдёт archived.
var itemStatus = schema.Values(
	"draft", "черновик",
	"active", "действует",
	"archived", "в архиве",
).In("ky", "draft", "долбоор", "active", "күчүндө", "archived", "архивде").
	In("en", "draft", "draft", "active", "active", "archived", "archived")

// NewRegistry — сущности системы.
func NewRegistry(sys *system.Client) (*schema.Registry, error) {
	item := &schema.Entity{
		Name:        "item",
		Tool:        "items_query",
		Title:       "Ищет записи",
		Description: "Записи системы «Пример» (документы, договоры). Видны записи, доступные вошедшему человеку.",
		Examples: []schema.Example{
			{Question: "Сколько действующих договоров?", Arguments: `{"filter":{"status":"действует","title":{"contains":"договор"}},"aggregate":{"metrics":{"count":true}}}`},
		},
		Key: "id",
		Fields: []schema.Field{
			{Name: "id", Type: schema.String, Description: "Номер записи.", Filterable: true, Sortable: true},
			{Name: "title", Type: schema.String, Description: "Название.", Filterable: true, Searchable: true, Sortable: true},
			{Name: "status", Type: schema.Enum, Description: "Статус.", Filterable: true, Groupable: true, Dictionary: itemStatus},
			{Name: "updated_at", Type: schema.DateTime, Description: "Когда изменена.", Filterable: true, Sortable: true},
		},
		DefaultFields: []string{"id", "title", "status"},
		DefaultSort:   []string{"-updated_at", "id"},
	}

	// GET /items?q=…&status=…&sort=-updated_at&page=2&per_page=50 → {"items":[…],"total":N}
	src := restsource.New(sys.Client).Map(item, restsource.Endpoint{
		Path: "items",
		Filters: []restsource.Filter{
			{Field: "title", Op: expr.Search, Param: "q"},
			{Field: "status", Op: expr.Eq, Param: "status"},
		},
		Sort:   &restsource.Sort{Param: "sort", Fields: []string{"updated_at", "id"}, Multi: true},
		Paging: restsource.Paging{Page: "page", PerPage: "per_page", MaxLimit: 100},
		Items:  "items", Total: "total",
	})
	item.Source = src

	reg := schema.NewRegistry().Add(item)
	return reg, reg.Validate()
}
