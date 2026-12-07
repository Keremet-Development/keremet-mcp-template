package i18n

import (
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	for h, want := range map[string]Lang{"": RU, "ky": KY, "ky-KG,ru;q=0.8": KY, "en-US": EN, "de, en;q=0.5": EN, "kg": KY, "fr": RU} {
		if got := Parse(h); got != want {
			t.Errorf("Parse(%q) = %s, ждали %s", h, got, want)
		}
	}
}

func TestCatalog(t *testing.T) {
	c := Catalog{KY: {"Даты — {tz}.": "Даталар — {tz}."}}
	stop := Track()
	if got := c.T(KY, "Даты — {tz}.", "{tz}", "Asia/Bishkek"); got != "Даталар — Asia/Bishkek." {
		t.Fatal(got)
	}
	schema := map[string]any{"properties": map[string]any{"a": map[string]any{"description": "Нет перевода", "enum": []any{"Даты — {tz}."}}}}
	out := c.Localize(EN, schema).(map[string]any)
	if out["properties"].(map[string]any)["a"].(map[string]any)["description"] != "Нет перевода" {
		t.Fatal(out)
	}
	if got := stop(); !slices.Equal(got, []string{"en: Нет перевода"}) {
		t.Fatalf("без перевода: %v", got)
	}
}
