package query

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
)

var relRe = regexp.MustCompile(`^([+-])(\d+)([dwmy])$`)

// coerce приводит значение из JSON к типу поля. Для дат понимает ISO 8601 и относительные значения:
// now, today, ±N(d|w|m|y), start_of_week|month|quarter|year.
func coerce(t schema.Type, v any, now time.Time) (any, error) {
	if n, ok := v.(json.Number); ok {
		v = n
	}
	switch t {
	case schema.String:
		switch s := v.(type) {
		case string:
			return s, nil
		case json.Number:
			return s.String(), nil
		}
		return nil, fmt.Errorf("ожидается строка")
	case schema.Integer:
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i, nil
			}
			f, err := n.Float64()
			if err == nil && f == math.Trunc(f) {
				return int64(f), nil
			}
		case string:
			if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return i, nil
			}
		case int64:
			return n, nil
		case int:
			return int64(n), nil
		case float64:
			if n == math.Trunc(n) {
				return int64(n), nil
			}
		}
		return nil, fmt.Errorf("ожидается целое число")
	case schema.Number:
		switch n := v.(type) {
		case json.Number:
			if f, err := n.Float64(); err == nil {
				return f, nil
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(strings.ReplaceAll(n, ",", ".")), 64); err == nil {
				return f, nil
			}
		case float64:
			return n, nil
		case int64:
			return float64(n), nil
		case int:
			return float64(n), nil
		}
		return nil, fmt.Errorf("ожидается число")
	case schema.Bool:
		switch b := v.(type) {
		case bool:
			return b, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(b)) {
			case "true", "да", "1":
				return true, nil
			case "false", "нет", "0":
				return false, nil
			}
		}
		return nil, fmt.Errorf("ожидается true или false")
	case schema.Date, schema.DateTime:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("ожидается дата строкой: ГГГГ-ММ-ДД или относительная (today, -7d)")
		}
		return parseTime(s, t == schema.Date, now)
	case schema.Enum:
		switch e := v.(type) {
		case string:
			return e, nil
		case json.Number:
			if i, err := e.Int64(); err == nil {
				return i, nil
			}
			return e.String(), nil
		}
		return nil, fmt.Errorf("ожидается название или код значения")
	}
	return nil, fmt.Errorf("неизвестный тип %q", t)
}

// parseTime — ISO 8601 или относительное значение в часовом поясе now.
func parseTime(s string, dateOnly bool, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	switch s {
	case "now":
		if dateOnly {
			return today, nil
		}
		return now, nil
	case "today":
		return today, nil
	case "start_of_week":
		wd := (int(today.Weekday()) + 6) % 7 // понедельник — начало
		return today.AddDate(0, 0, -wd), nil
	case "start_of_month":
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc), nil
	case "start_of_quarter":
		m := time.Month((int(now.Month())-1)/3*3 + 1)
		return time.Date(now.Year(), m, 1, 0, 0, 0, 0, loc), nil
	case "start_of_year":
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, loc), nil
	}
	if m := relRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[2])
		if m[1] == "-" {
			n = -n
		}
		base := today
		if !dateOnly {
			base = now
		}
		switch m[3] {
		case "d":
			return base.AddDate(0, 0, n), nil
		case "w":
			return base.AddDate(0, 0, 7*n), nil
		case "m":
			return base.AddDate(0, n, 0), nil
		}
		return base.AddDate(n, 0, 0), nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02", "02.01.2006"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			if dateOnly {
				return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc), nil
			}
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("дата %q не разобралась: ГГГГ-ММ-ДД, ДД.ММ.ГГГГ, ГГГГ-ММ-ДДTчч:мм:сс или относительная (today, -7d, +2w, start_of_month)", s)
}

// intArg — целое из *int с умолчанием и пределом.
func intArg(p *int, def, maxV int, field string, minV int) (int, error) {
	if p == nil {
		return def, nil
	}
	if *p < minV || *p > maxV {
		return 0, fmt.Errorf("%s: от %d до %d", field, minV, maxV)
	}
	return *p, nil
}

// outValue — значение для ответа: время — строкой (дата или RFC 3339).
func outValue(t schema.Type, v any) any {
	tm, ok := v.(time.Time)
	if !ok {
		return v
	}
	if t == schema.Date {
		return tm.Format("2006-01-02")
	}
	return tm.Format(time.RFC3339)
}
