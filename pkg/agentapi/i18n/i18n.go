// Package i18n — языки описаний инструментов: ru, ky, en.
//
// Инструменты отдаются на языке, на котором пишет человек: платформа передаёт его в Accept-Language
// (ru, ky, en; другое и пусто — ru). Источник текстов — русский в коде; переводы — каталог по русскому
// тексту (gettext): Catalog[KY]["Ищет конкурсы"] = "Конкурстарды издейт". Нет перевода — русский,
// и тест (Track) это ловит.
package i18n

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
)

// Lang — язык описаний.
type Lang string

const (
	RU Lang = "ru"
	KY Lang = "ky"
	EN Lang = "en"
)

// Langs — все поддерживаемые языки; RU — источник.
var Langs = []Lang{RU, KY, EN}

// Parse — язык из Accept-Language: первый из ru, ky (и kg), en по порядку предпочтения; иначе RU.
func Parse(header string) Lang {
	for _, part := range strings.Split(header, ",") {
		tag, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		tag, _, _ = strings.Cut(strings.ToLower(tag), "-")
		switch tag {
		case "ru":
			return RU
		case "ky", "kg", "kir":
			return KY
		case "en":
			return EN
		}
	}
	return RU
}

type ctxKey struct{}

// With — язык в контексте запроса.
func With(ctx context.Context, l Lang) context.Context { return context.WithValue(ctx, ctxKey{}, l) }

// From — язык запроса; нет — RU.
func From(ctx context.Context) Lang {
	if l, ok := ctx.Value(ctxKey{}).(Lang); ok {
		return l
	}
	return RU
}

// Catalog — переводы по русскому тексту.
type Catalog map[Lang]map[string]string

// Merge — каталог с добавленными переводами other (other важнее).
func (c Catalog) Merge(other Catalog) Catalog {
	out := Catalog{}
	for _, src := range []Catalog{c, other} {
		for l, m := range src {
			if out[l] == nil {
				out[l] = map[string]string{}
			}
			maps.Copy(out[l], m)
		}
	}
	return out
}

// T — текст на языке l. Подстановки — пары "{name}", значение: и в русском, и в переводе.
func (c Catalog) T(l Lang, ru string, pairs ...string) string {
	text := ru
	if l != RU && ru != "" {
		if tr, ok := c[l][ru]; ok && tr != "" {
			text = tr
		} else {
			miss(l, ru)
		}
	}
	if len(pairs) > 1 {
		text = strings.NewReplacer(pairs...).Replace(text)
	}
	return text
}

// Localize — копия JSON Schema (или любого JSON-значения) с переведёнными "title" и "description".
func (c Catalog) Localize(l Lang, v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if s, ok := val.(string); ok && (k == "description" || k == "title") {
				out[k] = c.T(l, s)
			} else {
				out[k] = c.Localize(l, val)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = c.Localize(l, val)
		}
		return out
	}
	return v
}

// Load — каталог из файлов <dir>/ky.json, <dir>/en.json ({"русский текст": "перевод"}).
func Load(fsys fs.FS, dir string) (Catalog, error) {
	c := Catalog{}
	for _, l := range Langs[1:] {
		b, err := fs.ReadFile(fsys, path.Join(dir, string(l)+".json"))
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("i18n: %s/%s.json: %w", dir, l, err)
		}
		c[l] = m
	}
	return c, nil
}

// MustLoad — Load для встроенных файлов: ошибка — паника при старте.
func MustLoad(fsys fs.FS, dir string) Catalog {
	c, err := Load(fsys, dir)
	if err != nil {
		panic(err)
	}
	return c
}

// --- проверка в тестах ---

var (
	trackMu sync.Mutex
	missing map[string]bool
)

func miss(l Lang, ru string) {
	trackMu.Lock()
	defer trackMu.Unlock()
	if missing != nil {
		missing[string(l)+": "+ru] = true
	}
}

// Track — начать сбор текстов без перевода; stop возвращает их (отсортированными). Для тестов:
// получить tools/list на каждом языке и проверить, что stop() пуст.
func Track() (stop func() []string) {
	trackMu.Lock()
	missing = map[string]bool{}
	trackMu.Unlock()
	return func() []string {
		trackMu.Lock()
		defer trackMu.Unlock()
		out := slices.Sorted(maps.Keys(missing))
		missing = nil
		return out
	}
}
