package schema

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
)

// DictValue — значение справочника: код (как в источнике) и названия по языкам (ru, ky).
type DictValue struct {
	Code   any
	Labels map[string]string
}

// Label — название на языке; нет — русское; нет и его — код.
// maxAmbiguous — сколько вариантов показать при неоднозначности: модели нужны несколько самых вероятных, не сотни.
const maxAmbiguous = 5

func (v DictValue) Label(lang string) string {
	if l := v.Labels[lang]; l != "" {
		return l
	}
	if l := v.Labels["ru"]; l != "" {
		return l
	}
	return fmt.Sprint(v.Code)
}

// Dictionary — справочник.
type Dictionary interface {
	Values(ctx context.Context) ([]DictValue, error)
}

// Static — справочник, заданный в коде.
type Static []DictValue

// Values — все значения.
func (s Static) Values(context.Context) ([]DictValue, error) { return s, nil }

// Values — сокращение: код → русское название.
func Values(pairs ...any) Static {
	if len(pairs)%2 != 0 {
		panic("schema.Values: пары код, название")
	}
	out := make(Static, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, DictValue{Code: pairs[i], Labels: map[string]string{"ru": fmt.Sprint(pairs[i+1])}})
	}
	return out
}

// In — названия на другом языке (ky, en): пары код, название. Сервер ищет значение по названию на любом
// из языков, а в описании filter модель видит названия на своём.
func (s Static) In(lang string, pairs ...any) Static {
	if len(pairs)%2 != 0 {
		panic("schema.Static.In: пары код, название")
	}
	out := make(Static, len(s))
	for i, v := range s {
		labels := map[string]string{}
		for k, l := range v.Labels {
			labels[k] = l
		}
		for j := 0; j < len(pairs); j += 2 {
			if fmt.Sprint(pairs[j]) == fmt.Sprint(v.Code) {
				labels[lang] = fmt.Sprint(pairs[j+1])
			}
		}
		out[i] = DictValue{Code: v.Code, Labels: labels}
	}
	return out
}

// Cached — справочник из источника с кэшем (значения из системы меняются редко).
type Cached struct {
	Load func(ctx context.Context) ([]DictValue, error)
	TTL  time.Duration

	mu     sync.Mutex
	values []DictValue
	at     time.Time
}

// Values — из кэша или заново.
func (c *Cached) Values(ctx context.Context) ([]DictValue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ttl := c.TTL
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	if c.values != nil && time.Since(c.at) < ttl {
		return c.values, nil
	}
	v, err := c.Load(ctx)
	if err != nil {
		if c.values != nil {
			return c.values, nil // лучше старые значения, чем ошибка
		}
		return nil, err
	}
	c.values, c.at = v, time.Now()
	return v, nil
}

// Resolution — чем стало название.
type Resolution struct {
	Code       any
	Found      bool
	Ambiguous  bool
	Candidates []string
}

// Resolve ищет значение по названию (ru, ky) или коду: без регистра, ё = е, лишние пробелы и знаки
// по краям не важны. Ровно одно совпадение — код; несколько — неоднозначно; ни одного — похожие.
func Resolve(ctx context.Context, d Dictionary, input any, lang string) (Resolution, error) {
	values, err := d.Values(ctx)
	if err != nil {
		return Resolution{}, err
	}
	// код как есть (число или строка-код)
	for _, v := range values {
		if expr.Equal(v.Code, input) {
			return Resolution{Code: v.Code, Found: true}, nil
		}
	}
	s, ok := input.(string)
	if !ok {
		return Resolution{Candidates: labels(values, lang, 10)}, nil
	}
	want := normalize(s)
	var exact []DictValue
	for _, v := range values {
		for _, l := range v.Labels {
			if normalize(l) == want {
				exact = append(exact, v)
				break
			}
		}
	}
	switch len(exact) {
	case 1:
		return Resolution{Code: exact[0].Code, Found: true}, nil
	case 0:
	default:
		return Resolution{Ambiguous: true, Candidates: labels(exact, lang, maxAmbiguous)}, nil
	}
	// Не точно: если название входит ровно в одно значение — это оно, иначе — варианты.
	var partial []DictValue
	for _, v := range values {
		for _, l := range v.Labels {
			if strings.Contains(normalize(l), want) || expr.SearchMatch(l, s) {
				partial = append(partial, v)
				break
			}
		}
	}
	if len(partial) == 1 {
		return Resolution{Code: partial[0].Code, Found: true}, nil
	}
	if len(partial) > 1 {
		return Resolution{Ambiguous: true, Candidates: labels(partial, lang, maxAmbiguous)}, nil
	}
	return Resolution{Candidates: similar(values, want, lang, 10)}, nil
}

// LabelOf — название кода на языке; нет такого кода — сам код.
func LabelOf(ctx context.Context, d Dictionary, code any, lang string) any {
	if code == nil {
		return nil
	}
	values, err := d.Values(ctx)
	if err != nil {
		return code
	}
	for _, v := range values {
		if expr.Equal(v.Code, code) {
			return v.Label(lang)
		}
	}
	return code
}

func normalize(s string) string {
	return strings.Trim(expr.Fold(s), ".,;:!?\"'«»()")
}

func labels(values []DictValue, lang string, max int) []string {
	out := make([]string, 0, min(len(values), max))
	for _, v := range values {
		if len(out) == max {
			break
		}
		out = append(out, v.Label(lang))
	}
	return out
}

// similar — значения, ближайшие по расстоянию Левенштейна (для «может, вы имели в виду»).
func similar(values []DictValue, want, lang string, max int) []string {
	type scored struct {
		label string
		d     int
	}
	var all []scored
	for _, v := range values {
		best := -1
		for _, l := range v.Labels {
			if d := Distance(normalize(l), want); best < 0 || d < best {
				best = d
			}
		}
		all = append(all, scored{v.Label(lang), best})
	}
	slices.SortStableFunc(all, func(a, b scored) int { return a.d - b.d })
	out := []string{}
	for _, s := range all {
		if len(out) == max {
			break
		}
		out = append(out, s.label)
	}
	return out
}

// Distance — расстояние Левенштейна по рунам.
func Distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// Suggest — до n ближайших имён (для UNKNOWN_FIELD).
func Suggest(names []string, want string, n int) []string {
	type scored struct {
		name string
		d    int
	}
	var all []scored
	for _, name := range names {
		d := Distance(name, want)
		if strings.Contains(name, want) || strings.Contains(want, name) {
			d = 0
		}
		if d <= max(2, len([]rune(want))/3) {
			all = append(all, scored{name, d})
		}
	}
	slices.SortStableFunc(all, func(a, b scored) int { return a.d - b.d })
	out := []string{}
	for _, s := range all {
		if len(out) == n {
			break
		}
		out = append(out, s.name)
	}
	return out
}
