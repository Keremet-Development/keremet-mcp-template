package schema

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Registry — все сущности сервера.
type Registry struct {
	// Limits — лимиты по умолчанию для всех сущностей.
	Limits Limits
	// RequireRowPolicy — у каждой непубличной сущности обязана быть область строк. Включается, когда
	// права целиком на сервере (самостоятельный сервер, прокси со служебным ключом).
	RequireRowPolicy bool
	// Language — язык названий справочников в ответах по умолчанию.
	Language string

	entities map[string]*Entity
	order    []string
}

// NewRegistry — пустой реестр с лимитами по умолчанию.
func NewRegistry() *Registry {
	return &Registry{Limits: DefaultLimits, Language: "ru", entities: map[string]*Entity{}}
}

// Add добавляет сущности. Проверка — в Validate (все сразу, чтобы связи могли ссылаться вперёд).
func (r *Registry) Add(entities ...*Entity) *Registry {
	for _, e := range entities {
		if _, dup := r.entities[e.Name]; !dup {
			r.order = append(r.order, e.Name)
		}
		r.entities[e.Name] = e
	}
	return r
}

// Entity — сущность по имени.
func (r *Registry) Entity(name string) (*Entity, bool) {
	e, ok := r.entities[name]
	return e, ok
}

// Entities — все сущности в порядке добавления.
func (r *Registry) Entities() []*Entity {
	out := make([]*Entity, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.entities[n])
	}
	return out
}

// LimitsOf — лимиты сущности.
func (r *Registry) LimitsOf(e *Entity) Limits { return r.Limits.Merge(e.Limits) }

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	toolRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
)

// Validate проверяет описание целиком. Ошибка описания — сервер не должен стартовать.
func (r *Registry) Validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	tools := map[string]string{}

	for _, name := range r.order {
		e := r.entities[name]
		at := "сущность " + e.Name
		if !nameRe.MatchString(e.Name) {
			fail("%s: имя — латиница в нижнем регистре, цифры и _", at)
		}
		if e.Source == nil {
			fail("%s: не задан Source", at)
		}
		if e.Tool != "" {
			if !toolRe.MatchString(e.Tool) {
				fail("%s: имя инструмента %q — латиница, цифры, _, до 63 символов", at, e.Tool)
			}
			if other, dup := tools[e.Tool]; dup {
				fail("%s: инструмент %q уже у сущности %s", at, e.Tool, other)
			}
			tools[e.Tool] = e.Name
			if e.Title == "" || e.Description == "" {
				fail("%s: у инструмента нужны Title (людям) и Description (модели)", at)
			}
		}
		if r.RequireRowPolicy && !e.Public && e.Rows == nil {
			fail("%s: права на сервере — нужна область строк Rows (или Public: true для открытых данных)", at)
		}

		seen := map[string]bool{}
		for _, f := range e.Fields {
			fa := at + ", поле " + f.Name
			if !nameRe.MatchString(f.Name) {
				fail("%s: имя — латиница в нижнем регистре, цифры и _", fa)
			}
			if seen[f.Name] {
				fail("%s: повтор", fa)
			}
			seen[f.Name] = true
			if f.Type.Operators() == nil {
				fail("%s: неизвестный тип %q", fa, f.Type)
			}
			if f.Type == Enum && f.Dictionary == nil {
				fail("%s: у enum нужен Dictionary", fa)
			}
			if f.Searchable && f.Type != String {
				fail("%s: search — только у строк", fa)
			}
			if f.Deprecated != "" {
				if _, ok := e.Field(f.Deprecated); !ok {
					fail("%s: замена %q не найдена", fa, f.Deprecated)
				}
			}
			if f.Computed != nil {
				for _, d := range f.Computed.DependsOn {
					if _, ok := e.Field(d); !ok {
						fail("%s: зависит от неизвестного поля %q", fa, d)
					}
				}
			}
		}
		key, ok := e.Field(e.Key)
		switch {
		case e.Key == "":
			fail("%s: не задан Key", at)
		case !ok:
			fail("%s: ключ %q — не поле сущности", at, e.Key)
		case key.Computed != nil:
			fail("%s: ключ не может быть вычисляемым", at)
		case key.Visibility != nil:
			fail("%s: ключ виден всегда — у него не может быть Visibility", at)
		}
		for _, rel := range e.Relations {
			ra := at + ", связь " + rel.Name
			if !nameRe.MatchString(rel.Name) {
				fail("%s: имя — латиница в нижнем регистре, цифры и _", ra)
			}
			if seen[rel.Name] {
				fail("%s: имя занято полем или связью", ra)
			}
			seen[rel.Name] = true
			if rel.Cardinality != One && rel.Cardinality != Many {
				fail("%s: Cardinality — one или many", ra)
			}
			if _, ok := e.Field(rel.LocalKey); !ok {
				fail("%s: LocalKey %q — не поле %s", ra, rel.LocalKey, e.Name)
			}
			t, ok := r.entities[rel.Target]
			if !ok {
				fail("%s: нет сущности %q", ra, rel.Target)
				continue
			}
			if _, ok := t.Field(rel.TargetKey); !ok {
				fail("%s: TargetKey %q — не поле %s", ra, rel.TargetKey, t.Name)
			}
		}
		for _, p := range e.DefaultFields {
			if _, err := r.ResolvePath(e, p); err != nil {
				fail("%s: DefaultFields: %v", at, err)
			}
		}
		for _, s := range e.DefaultSort {
			f, ok := e.Field(strings.TrimPrefix(s, "-"))
			if !ok || !f.Sortable {
				fail("%s: DefaultSort %q — не сортируемое поле", at, s)
			}
		}
	}
	return errors.Join(errs...)
}

// Path — путь к полю через связи «один»: position.name → [position] + name.
type Path struct {
	Relations []*Relation
	Entities  []*Entity // сущность на каждом шаге: [исходная, цель position]
	Field     *Field
}

// Last — сущность, которой принадлежит поле.
func (p Path) Last() *Entity { return p.Entities[len(p.Entities)-1] }

// ErrUnknownPath — нет такого поля или связи.
type ErrUnknownPath struct {
	Entity   *Entity
	Segment  string
	Path     string
	Many     bool // сегмент — связь «много»: через точку нельзя
	Relation bool // путь кончается связью, а не полем
}

func (e *ErrUnknownPath) Error() string {
	switch {
	case e.Many:
		return fmt.Sprintf("%s: %q — связь «много», через точку нельзя (используйте expand или фильтр any)", e.Path, e.Segment)
	case e.Relation:
		return fmt.Sprintf("%s: %q — связь, укажите её поле через точку", e.Path, e.Segment)
	}
	return fmt.Sprintf("%s: у %s нет поля %q", e.Path, e.Entity.Name, e.Segment)
}

// ResolvePath разбирает путь. Через точку — только связи «один».
func (r *Registry) ResolvePath(e *Entity, path string) (Path, error) {
	parts := strings.Split(path, ".")
	p := Path{Entities: []*Entity{e}}
	cur := e
	for i, seg := range parts {
		last := i == len(parts)-1
		if last {
			if f, ok := cur.Field(seg); ok {
				p.Field = f
				return p, nil
			}
			if _, ok := cur.Relation(seg); ok {
				return Path{}, &ErrUnknownPath{Entity: cur, Segment: seg, Path: path, Relation: true}
			}
			return Path{}, &ErrUnknownPath{Entity: cur, Segment: seg, Path: path}
		}
		rel, ok := cur.Relation(seg)
		if !ok {
			return Path{}, &ErrUnknownPath{Entity: cur, Segment: seg, Path: path}
		}
		if rel.Cardinality == Many {
			return Path{}, &ErrUnknownPath{Entity: cur, Segment: seg, Path: path, Many: true}
		}
		cur = r.entities[rel.Target]
		p.Relations = append(p.Relations, rel)
		p.Entities = append(p.Entities, cur)
	}
	return Path{}, &ErrUnknownPath{Entity: cur, Segment: path, Path: path}
}

// Paths — все пути, которые можно выбрать у сущности: свои поля и поля связей «один» до глубины depth.
func (r *Registry) Paths(e *Entity, depth int) []string {
	var out []string
	var walk func(cur *Entity, prefix string, d int, seen map[string]bool)
	walk = func(cur *Entity, prefix string, d int, seen map[string]bool) {
		for _, f := range cur.Fields {
			if f.Deprecated == "" {
				out = append(out, prefix+f.Name)
			}
		}
		if d == 0 {
			return
		}
		for _, rel := range cur.Relations {
			t, ok := r.entities[rel.Target]
			if !ok || rel.Cardinality != One || seen[t.Name] {
				continue
			}
			next := map[string]bool{t.Name: true}
			for k := range seen {
				next[k] = true
			}
			walk(t, prefix+rel.Name+".", d-1, next)
		}
	}
	walk(e, "", depth, map[string]bool{e.Name: true})
	return out
}
