package query

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
)

// cursorState — продолжение выдачи: значения ключей сортировки последней записи (keyset) или смещение.
type cursorState struct {
	Query  string `json:"q"`
	After  []tval `json:"a,omitempty"`
	Offset int    `json:"o,omitempty"`
}

// tval — значение с типом: JSON теряет разницу между временем, строкой и числом.
type tval struct {
	T string `json:"t"`
	V any    `json:"v,omitempty"`
}

func toTval(v any) tval {
	switch x := v.(type) {
	case nil:
		return tval{T: "z"}
	case time.Time:
		return tval{T: "t", V: x.Format(time.RFC3339Nano)}
	case bool:
		return tval{T: "b", V: x}
	case string:
		return tval{T: "s", V: x}
	}
	if f, ok := expr.Number(v); ok {
		if f == float64(int64(f)) {
			return tval{T: "i", V: int64(f)}
		}
		return tval{T: "f", V: f}
	}
	return tval{T: "s", V: v}
}

func (t tval) value() (any, error) {
	switch t.T {
	case "z":
		return nil, nil
	case "t":
		s, _ := t.V.(string)
		return time.Parse(time.RFC3339Nano, s)
	case "b":
		b, _ := t.V.(bool)
		return b, nil
	case "s":
		s, _ := t.V.(string)
		return s, nil
	case "i":
		f, _ := t.V.(float64)
		return int64(f), nil
	case "f":
		f, _ := t.V.(float64)
		return f, nil
	}
	return nil, errors.New("неизвестный тип значения")
}

func afterValues(vals []any) []tval {
	out := make([]tval, len(vals))
	for i, v := range vals {
		out[i] = toTval(v)
	}
	return out
}

func (c *cursorState) after() ([]any, error) {
	out := make([]any, len(c.After))
	for i, t := range c.After {
		v, err := t.value()
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// encodeCursor — base64url(json) + "." + HMAC: курсор нельзя подделать, чтобы перескочить права.
func encodeCursor(secret []byte, c cursorState) string {
	body, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func decodeCursor(secret []byte, s, fingerprint string) (*cursorState, error) {
	invalid := apierr.New(apierr.InvalidArgument, apierr.ReasonCursorInvalid, "Курсор испорчен.").
		WithHint("Начните без cursor.")
	bodyPart, sigPart, ok := cutLast(s, ".")
	if !ok {
		return nil, invalid
	}
	body, err1 := base64.RawURLEncoding.DecodeString(bodyPart)
	sig, err2 := base64.RawURLEncoding.DecodeString(sigPart)
	if err1 != nil || err2 != nil {
		return nil, invalid
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)[:16]) {
		return nil, invalid
	}
	var c cursorState
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, invalid
	}
	if c.Query != fingerprint {
		return nil, apierr.New(apierr.InvalidArgument, apierr.ReasonCursorMismatch,
			"Курсор от другого запроса: фильтр, сортировка или ids изменились.").
			WithHint("С cursor передавайте те же filter, sort и ids, что в первом запросе, или начните без cursor.")
	}
	return &c, nil
}

func cutLast(s, sep string) (string, string, bool) {
	for i := len(s) - len(sep); i >= 0; i-- {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return "", "", false
}

func hashString(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

func errorsAs[T any](err error, target *T) bool { return errors.As(err, target) }
