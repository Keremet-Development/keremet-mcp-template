package expr

import (
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	day := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	r := Record{"id": int64(7), "name": "Главный Специалист", "deadline": day, "score": 4.5, "note": nil, "active": true}

	cases := []struct {
		name string
		node Node
		want bool
	}{
		{"нет условия", nil, true},
		{"eq число разных типов", Cmp{"id", Eq, float64(7)}, true},
		{"ne", Cmp{"id", Ne, int64(8)}, true},
		{"in", Cmp{"id", In, []any{int64(1), int64(7)}}, true},
		{"nin", Cmp{"id", Nin, []any{int64(7)}}, false},
		{"gte дата", Cmp{"deadline", Gte, day}, true},
		{"lt дата", Cmp{"deadline", Lt, day}, false},
		{"between", Cmp{"score", Between, []any{4.0, 5.0}}, true},
		{"contains без регистра", Cmp{"name", Contains, "специалист"}, true},
		{"starts_with", Cmp{"name", StartsWith, "глав"}, true},
		{"search по началам слов", Cmp{"name", Search, "спец глав"}, true},
		{"search нет слова", Cmp{"name", Search, "ведущий"}, false},
		{"is_null true", Cmp{"note", IsNull, true}, true},
		{"is_null false", Cmp{"note", IsNull, false}, false},
		{"null не равен", Cmp{"note", Eq, "x"}, false},
		{"null ne", Cmp{"note", Ne, "x"}, true},
		{"bool", Cmp{"active", Eq, true}, true},
		{"and", And{Cmp{"id", Eq, int64(7)}, Cmp{"active", Eq, false}}, false},
		{"or", Or{Cmp{"id", Eq, int64(1)}, Cmp{"active", Eq, true}}, true},
		{"not", Not{Cmp{"id", Eq, int64(7)}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Match(c.node, r)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("Match = %v, ждали %v", got, c.want)
			}
		})
	}
}

func TestMatchRelIsError(t *testing.T) {
	if _, err := Match(Rel{Relation: "candidates"}, Record{}); err == nil {
		t.Fatal("Rel в памяти должен быть ошибкой")
	}
}

func TestConjAndConjuncts(t *testing.T) {
	a, b := Cmp{"a", Eq, 1}, Cmp{"b", Eq, 2}
	if Conj() != nil || Conj(nil, nil) != nil {
		t.Fatal("пустое И — nil")
	}
	if n := Conj(a); n != Node(a) {
		t.Fatal("одно условие — само условие")
	}
	got := Conjuncts(Conj(And{a}, b))
	if len(got) != 2 {
		t.Fatalf("Conjuncts = %v", got)
	}
	if f := Fields(And{a, Or{b, Not{Cmp{"a", Gt, 0}}}}); len(f) != 2 {
		t.Fatalf("Fields = %v", f)
	}
}

func TestFold(t *testing.T) {
	if Fold("  Ёлка   Зелёная ") != "елка зеленая" {
		t.Fatal(Fold("  Ёлка   Зелёная "))
	}
}

func TestSimplify(t *testing.T) {
	a := Cmp{"a", Eq, 1}
	if !IsFalse(Simplify(And{a, Const(false)})) {
		t.Fatal("И с ложью — ложь")
	}
	if Simplify(And{Const(true)}) != nil {
		t.Fatal("И из истины — без условия")
	}
	if Simplify(Or{a, Const(true)}) != nil {
		t.Fatal("ИЛИ с истиной — без условия")
	}
	if got := Simplify(Or{a, Const(false)}); got != Node(a) {
		t.Fatalf("ИЛИ с ложью — второе условие, а не %v", got)
	}
	if !IsFalse(Simplify(Not{nil})) {
		t.Fatal("НЕ «без условия» — ложь")
	}
}
