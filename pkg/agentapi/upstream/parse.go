package upstream

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
)

// Parsed — что удалось понять из тела ошибки системы. Тело целиком дальше не идёт никогда.
type Parsed struct {
	Message    string
	Code       string // код ошибки системы (строкой), если есть
	Violations []apierr.FieldViolation
	// GRPC — код gRPC, если тело — gRPC status JSON.
	GRPC *apierr.Code
}

// Parser узнаёт свой формат тела. ok=false — не его формат.
type Parser interface {
	Parse(contentType string, body []byte) (p Parsed, ok bool)
}

// ParserFunc — функция как Parser.
type ParserFunc func(contentType string, body []byte) (Parsed, bool)

// Parse реализует Parser.
func (f ParserFunc) Parse(ct string, b []byte) (Parsed, bool) { return f(ct, b) }

// DefaultParsers — по очереди, первый узнавший побеждает (errors.md, «Тело ошибки системы»).
func DefaultParsers() []Parser {
	return []Parser{ParserFunc(problem), ParserFunc(laravel), ParserFunc(errorObject), ParserFunc(grpcStatus),
		ParserFunc(messageOnly), ParserFunc(plainText)}
}

func object(ct string, b []byte) (map[string]any, bool) {
	if !strings.Contains(ct, "json") && !(len(b) > 0 && b[0] == '{') {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil, false
	}
	return m, true
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// problem — RFC 9457.
func problem(ct string, b []byte) (Parsed, bool) {
	m, ok := object(ct, b)
	if !ok || (!strings.Contains(ct, "problem+json") && (m["title"] == nil || m["status"] == nil)) {
		return Parsed{}, false
	}
	p := Parsed{Message: firstNonEmpty(str(m["detail"]), str(m["title"])), Code: lastSegment(str(m["type"]))}
	p.Violations = violations(m["errors"])
	if p.Violations == nil {
		p.Violations = violations(m["invalid-params"])
	}
	return p, true
}

// laravel — {"message", "errors": {"поле": ["…"]}}.
func laravel(ct string, b []byte) (Parsed, bool) {
	m, ok := object(ct, b)
	if !ok {
		return Parsed{}, false
	}
	errs, isMap := m["errors"].(map[string]any)
	if !isMap || m["message"] == nil {
		return Parsed{}, false
	}
	return Parsed{Message: str(m["message"]), Violations: violations(errs)}, true
}

// errorObject — {"error": {"code", "message"}} и {"error": "…"}.
func errorObject(ct string, b []byte) (Parsed, bool) {
	m, ok := object(ct, b)
	if !ok {
		return Parsed{}, false
	}
	switch e := m["error"].(type) {
	case string:
		return Parsed{Message: firstNonEmpty(str(m["error_description"]), str(m["message"]), e), Code: e}, true
	case map[string]any:
		return Parsed{Message: str(e["message"]), Code: fmt.Sprint(firstNonNil(e["code"], e["status"], "")),
			Violations: violations(firstNonNil(e["errors"], e["details"]))}, true
	}
	return Parsed{}, false
}

var grpcCodes = []apierr.Code{"OK", apierr.Cancelled, apierr.Unknown, apierr.InvalidArgument, apierr.DeadlineExceeded,
	apierr.NotFound, apierr.AlreadyExists, apierr.PermissionDenied, apierr.ResourceExhausted, apierr.FailedPrecondition,
	apierr.Aborted, apierr.OutOfRange, apierr.Unimplemented, apierr.Internal, apierr.Unavailable, apierr.DataLoss,
	apierr.Unauthenticated}

// grpcStatus — {"code": n, "message", "details"} (grpc-gateway).
func grpcStatus(ct string, b []byte) (Parsed, bool) {
	m, ok := object(ct, b)
	if !ok {
		return Parsed{}, false
	}
	n, isNum := m["code"].(float64)
	if !isNum || m["message"] == nil || n < 1 || int(n) >= len(grpcCodes) {
		return Parsed{}, false
	}
	c := grpcCodes[int(n)]
	return Parsed{Message: str(m["message"]), Code: string(c), GRPC: &c}, true
}

// messageOnly — {"message": "…"}, {"errors": [{"message"}]}, {"success": false, "msg": "…"}.
func messageOnly(ct string, b []byte) (Parsed, bool) {
	m, ok := object(ct, b)
	if !ok {
		return Parsed{}, false
	}
	if msg := firstNonEmpty(str(m["message"]), str(m["msg"]), str(m["detail"]), str(m["description"])); msg != "" {
		return Parsed{Message: msg, Code: str(m["code"])}, true
	}
	if list, ok := m["errors"].([]any); ok && len(list) > 0 {
		var msgs []string
		for _, e := range list {
			switch x := e.(type) {
			case string:
				msgs = append(msgs, x)
			case map[string]any:
				msgs = append(msgs, str(x["message"]))
			}
		}
		return Parsed{Message: strings.Join(msgs, "; "), Violations: violations(list)}, true
	}
	return Parsed{}, true // JSON без сообщения — только статус
}

// plainText — первые 200 символов, если похоже на фразу (не HTML, не трассировка).
func plainText(ct string, b []byte) (Parsed, bool) {
	s := strings.TrimSpace(string(b))
	if s == "" || strings.Contains(ct, "html") || strings.HasPrefix(s, "<") || !utf8.ValidString(s) ||
		strings.Count(s, "\n") > 3 {
		return Parsed{}, true
	}
	return Parsed{Message: truncate(s, 200)}, true
}

// violations — ошибки полей из распространённых форм.
func violations(v any) []apierr.FieldViolation {
	var out []apierr.FieldViolation
	switch x := v.(type) {
	case map[string]any: // Laravel: {"поле": ["…", "…"]} или {"поле": "…"}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			var msgs []string
			switch m := x[k].(type) {
			case []any:
				for _, s := range m {
					msgs = append(msgs, fmt.Sprint(s))
				}
			default:
				msgs = append(msgs, fmt.Sprint(m))
			}
			out = append(out, apierr.FieldViolation{Field: k, Description: strings.Join(msgs, " ")})
		}
	case []any: // [{"field"|"name"|"pointer"|"path", "message"|"reason"|"detail"}]
		for _, e := range x {
			m, ok := e.(map[string]any)
			if !ok {
				continue
			}
			field := firstNonEmpty(str(m["field"]), str(m["name"]), str(m["pointer"]), str(m["path"]), str(m["property"]))
			if field == "" {
				continue
			}
			out = append(out, apierr.FieldViolation{Field: strings.TrimPrefix(field, "#/"),
				Description: firstNonEmpty(str(m["message"]), str(m["reason"]), str(m["detail"]))})
		}
	}
	return out
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func firstNonNil(vs ...any) any {
	for _, v := range vs {
		if v != nil {
			return v
		}
	}
	return nil
}

func lastSegment(s string) string {
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// --- вычистка ---

var (
	reURL  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+`)
	reIP   = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b|\[?[0-9a-fA-F]{1,4}(:[0-9a-fA-F]{0,4}){4,7}\]?`)
	rePath = regexp.MustCompile(`(?:[A-Za-z]:\\|/)(?:[\w.-]+[/\\])+[\w.-]+(?::\d+)?`)
	reHost = regexp.MustCompile(`(?i)\b[a-z0-9-]+(\.[a-z0-9-]+)*\.(lan|local|internal|corp|kg|ru|com|net|org|io|dev)\b(:\d+)?`)
	reSQL  = regexp.MustCompile(`(?is)\b(SQLSTATE|select\s.+\sfrom|insert\s+into|update\s.+\sset|delete\s+from)\b.*`)
	reWS   = regexp.MustCompile(`\s+`)
)

// Sanitize убирает из текста системы адреса, хосты, IP, пути файлов и SQL; обрезает до n символов.
func Sanitize(s string, n int) string {
	s = reSQL.ReplaceAllString(s, "…")
	s = reURL.ReplaceAllString(s, "…")
	s = reIP.ReplaceAllString(s, "…")
	s = rePath.ReplaceAllString(s, "…")
	s = reHost.ReplaceAllString(s, "…")
	s = strings.TrimSpace(reWS.ReplaceAllString(s, " "))
	return truncate(s, n)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
