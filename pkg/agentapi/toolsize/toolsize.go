// Package toolsize — пределы размера описаний инструментов MCP и проверка tools/list.
//
// Описания инструментов (name + description + inputSchema) агент отправляет модели в каждом запросе:
// сервер сверх пределов не помещается в контекст и ломает всех агентов, к которым подключён, а платформа
// скрывает такие инструменты от модели. Пределы согласованы с платформой; меняются здесь, в одном месте.
package toolsize

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// ToolMax — инструмент целиком (name + description + inputSchema), символов.
	ToolMax = 8000
	// QueryTarget — цель для *_query.
	QueryTarget = 5000
	// DescriptionMax — описание инструмента.
	DescriptionMax = 1500
	// ServerMax — сумма по серверу.
	ServerMax = 40000
	// ToolsMax — инструментов на сервере.
	ToolsMax = 30
)

// Size — размер инструмента так, как его считает платформа, в символах.
func Size(t *mcp.Tool) int {
	b, _ := json.Marshal(t.InputSchema)
	return utf8.RuneCountInString(t.Name) + utf8.RuneCountInString(t.Description) + utf8.RuneCount(b)
}

// Check — таблица размеров (по убыванию, с самыми большими $defs) и список нарушений пределов.
func Check(tools []*mcp.Tool) (report string, problems []string) {
	type row struct {
		name string
		size int
		defs string
	}
	rows := make([]row, 0, len(tools))
	total := 0
	for _, t := range tools {
		r := row{name: t.Name, size: Size(t), defs: biggestDefs(t.InputSchema)}
		rows = append(rows, r)
		total += r.size
		limit := ToolMax
		if strings.HasSuffix(t.Name, "_query") {
			limit = QueryTarget
		}
		if r.size > limit {
			problems = append(problems, fmt.Sprintf("%s: %d символов, предел %d", t.Name, r.size, limit))
		}
		if n := utf8.RuneCountInString(t.Description); n > DescriptionMax {
			problems = append(problems, fmt.Sprintf("%s: описание %d символов, предел %d", t.Name, n, DescriptionMax))
		}
	}
	if total > ServerMax {
		problems = append(problems, fmt.Sprintf("сервер: %d символов, предел %d", total, ServerMax))
	}
	if len(tools) > ToolsMax {
		problems = append(problems, fmt.Sprintf("сервер: %d инструментов, предел %d", len(tools), ToolsMax))
	}
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(b.size, a.size) })
	var sb strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&sb, "%-32s %7d  %s\n", r.name, r.size, r.defs)
	}
	fmt.Fprintf(&sb, "%-32s %7d\n", fmt.Sprintf("всего (%d)", len(tools)), total)
	return sb.String(), problems
}

// biggestDefs — три самых больших $defs схемы: видно, что раздуло.
func biggestDefs(schema any) string {
	b, _ := json.Marshal(schema)
	var s struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if json.Unmarshal(b, &s) != nil || len(s.Defs) == 0 {
		return ""
	}
	type def struct {
		name string
		size int
	}
	var defs []def
	for k, v := range s.Defs {
		defs = append(defs, def{k, utf8.RuneCount(v)})
	}
	slices.SortFunc(defs, func(a, b def) int { return cmp.Compare(b.size, a.size) })
	var parts []string
	for _, d := range defs[:min(3, len(defs))] {
		parts = append(parts, fmt.Sprintf("%s %d", d.name, d.size))
	}
	return "$defs: " + strings.Join(parts, ", ")
}
