// Package texts — переводы описаний инструментов сервера на ky и en (русский — в коде).
//
// Ключ — русский текст как в коде (Title, Description, вопрос примера, описание связи, аргумента команды,
// instructions), значение — перевод. Тест TestToolsInEveryLanguage ловит текст без перевода.
package texts

import (
	"embed"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
)

//go:embed *.json
var files embed.FS

// Catalog — переводы сервера.
var Catalog = i18n.MustLoad(files, ".")
