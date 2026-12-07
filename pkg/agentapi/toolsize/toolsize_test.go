package toolsize

import "testing"

// Считать как платформа: json.dumps в Python — пробел после «,» и «:» вне строк, кириллица как есть.
func TestJSONLenLikePlatform(t *testing.T) {
	v := map[string]any{"a": `x, "y": z`, "b": []int{1, 2}, "c": "дата"}
	want := len([]rune(`{"a": "x, \"y\": z", "b": [1, 2], "c": "дата"}`))
	if got := JSONLen(v); got != want {
		t.Fatalf("JSONLen = %d, ждали %d", got, want)
	}
}
