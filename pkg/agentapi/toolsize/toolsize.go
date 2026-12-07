// Package toolsize — пределы размера описаний инструментов MCP и проверка tools/list.
//
// Описания инструментов агент отправляет модели в каждом запросе: сервер сверх пределов не помещается
// в контекст и ломает всех агентов, к которым подключён, а платформа скрывает такие инструменты от модели.
//
// Пределы — обязательная рекомендация: в них нужно укладываться; превысить можно, только если без
// потери качества никак (тогда — явно, с причиной, см. Check). Меняются здесь, в одном месте.
package toolsize

import (
	"bytes"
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
	// ServerMax — сумма по серверу (на каждом языке).
	ServerMax = 50000
	// ServerTarget — к чему стремиться: сверх — замечание в отчёте, не ошибка.
	ServerTarget = 40000
	// ToolsMax — инструментов на сервере.
	ToolsMax = 30
)

// Size — размер инструмента так, как его считает платформа: весь объект (name, title, description, inputSchema,
// outputSchema, annotations), в символах.
func Size(t *mcp.Tool) int { return JSONLen(t) }

// JSONLen — длина JSON в символах так, как считает платформа: json.dumps в Python по умолчанию — кириллица
// без экранирования, пробел после «,» и «:» вне строк.
func JSONLen(v any) int {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	b := bytes.TrimRight(buf.Bytes(), "\n")
	n, inString := utf8.RuneCount(b), false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString && (c == ',' || c == ':'):
			n++
		}
	}
	return n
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
	note := ""
	if total > ServerTarget {
		note = fmt.Sprintf("  (больше цели %d: уберите лишние связи и поля, если это не ухудшит ответы)", ServerTarget)
	}
	if len(tools) > ToolsMax {
		problems = append(problems, fmt.Sprintf("сервер: %d инструментов, предел %d", len(tools), ToolsMax))
	}
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(b.size, a.size) })
	var sb strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&sb, "%-32s %7d  %s\n", r.name, r.size, r.defs)
	}
	fmt.Fprintf(&sb, "%-32s %7d%s\n", fmt.Sprintf("всего (%d)", len(tools)), total, note)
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
