package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

func server(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL + "/api/", Auth: Forward{},
		sleep: func(context.Context, time.Duration) error { return nil }}
}

var user = caller.Caller{User: &caller.User{ID: "7", Subject: "21001"}, Token: "tok"}

func call(c *Client, r Request) *apierr.Error {
	_, err := c.Do(context.Background(), user, r)
	if err == nil {
		return nil
	}
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		panic(err)
	}
	return ae
}

func TestStatusTable(t *testing.T) {
	cases := []struct {
		status int
		code   apierr.Code
		reason string
	}{
		{302, apierr.Internal, apierr.ReasonUpstreamBadResponse},
		{400, apierr.InvalidArgument, apierr.ReasonUpstreamRejected},
		{401, apierr.Unauthenticated, apierr.ReasonTokenInvalid},
		{403, apierr.PermissionDenied, apierr.ReasonUpstreamRejected},
		{404, apierr.NotFound, apierr.ReasonUpstreamRejected},
		{405, apierr.Unimplemented, apierr.ReasonUpstreamRejected},
		{406, apierr.Internal, apierr.ReasonUpstreamBadResponse},
		{408, apierr.DeadlineExceeded, apierr.ReasonUpstreamTimeout},
		{409, apierr.Aborted, apierr.ReasonUpstreamRejected},
		{410, apierr.NotFound, apierr.ReasonUpstreamRejected},
		{413, apierr.InvalidArgument, apierr.ReasonUpstreamRejected},
		{418, apierr.FailedPrecondition, apierr.ReasonUpstreamRejected},
		{422, apierr.InvalidArgument, apierr.ReasonUpstreamRejected},
		{423, apierr.FailedPrecondition, apierr.ReasonUpstreamRejected},
		{429, apierr.ResourceExhausted, apierr.ReasonRateLimited},
		{451, apierr.PermissionDenied, apierr.ReasonUpstreamRejected},
		{499, apierr.Cancelled, apierr.ReasonCancelled},
		{500, apierr.Internal, apierr.ReasonUpstreamRejected},
		{501, apierr.Unimplemented, apierr.ReasonUpstreamRejected},
		{502, apierr.Unavailable, apierr.ReasonUpstreamUnavailable},
		{503, apierr.Unavailable, apierr.ReasonUpstreamUnavailable},
		{504, apierr.DeadlineExceeded, apierr.ReasonUpstreamTimeout},
		{507, apierr.Internal, apierr.ReasonUpstreamRejected},
	}
	for _, c := range cases {
		cl := server(t, func(w http.ResponseWriter, r *http.Request) {
			if c.status == 302 {
				w.Header().Set("Location", "/elsewhere")
			}
			w.Header().Set("X-Request-Id", "sys-1")
			w.WriteHeader(c.status)
		})
		e := call(cl, Request{Path: "x"})
		if e == nil || e.Code != c.code || e.Reason != c.reason {
			t.Errorf("%d: %+v", c.status, e)
			continue
		}
		if e.Details.Upstream == nil || e.Details.Upstream.Status != c.status || e.Details.Upstream.RequestID != "sys-1" {
			t.Errorf("%d: upstream %+v", c.status, e.Details.Upstream)
		}
	}
	// служебный ключ: 401 — ошибка настройки, а не «войдите»
	cl := server(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	cl.Auth = Service{Token: "svc"}
	if e := call(cl, Request{}); e.Code != apierr.Internal {
		t.Errorf("401 со служебным ключом: %v", e)
	}
	// 412 у команды — TARGET_CHANGED
	cl = server(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(412) })
	if e := call(cl, Request{Method: "PATCH", Write: true}); e.Reason != apierr.ReasonTargetChanged {
		t.Errorf("412 команды: %v", e)
	}
	// переопределение
	cl = server(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(418) })
	cl.Status = StatusMap{418: {Code: apierr.Unavailable, Reason: "TEAPOT"}}
	if e := call(cl, Request{}); e.Reason != "TEAPOT" {
		t.Errorf("переопределение: %v", e)
	}
}

func TestBodies(t *testing.T) {
	cases := []struct {
		name, ct, body string
		status         int
		msg            string
		fields         []string
		code           apierr.Code
	}{
		{"problem", "application/problem+json", `{"type":"urn:x:duplicate","title":"Conflict","status":409,"detail":"Запись уже существует"}`,
			409, "Запись уже существует", nil, apierr.AlreadyExists},
		{"laravel", "application/json", `{"message":"The given data was invalid.","errors":{"email":["Неверный email"],"pin":["Обязательно","14 цифр"]},"debug":{"sql":"select * from users where pin=2010"}}`,
			422, "The given data was invalid.", []string{"email", "pin"}, apierr.InvalidArgument},
		{"error object", "application/json", `{"error":{"code":"NO_SLOTS","message":"Нет свободных мест"}}`, 400, "Нет свободных мест", nil, apierr.InvalidArgument},
		{"error string", "application/json", `{"error":"invalid_grant","error_description":"Срок истёк"}`, 400, "Срок истёк", nil, apierr.InvalidArgument},
		{"grpc", "application/json", `{"code":6,"message":"already exists","details":[]}`, 409, "already exists", nil, apierr.AlreadyExists},
		{"errors list", "application/json", `{"errors":[{"field":"title","message":"Пусто"}]}`, 422, "Пусто", []string{"title"}, apierr.InvalidArgument},
		{"text", "text/plain", `Конкурс закрыт`, 423, "Конкурс закрыт", nil, apierr.FailedPrecondition},
		{"html", "text/html", `<html><body>nginx</body></html>`, 502, "Система временно недоступна.", nil, apierr.Unavailable},
		{"stack", "text/plain", "PDOException at /var/www/app/Models/User.php:42\n#0 a\n#1 b\n#2 c\n#3 d", 500, "Ошибка в системе.", nil, apierr.Internal},
	}
	for _, c := range cases {
		cl := server(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.ct)
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		e := call(cl, Request{})
		if e.Code != c.code || !strings.Contains(e.Message, c.msg) {
			t.Errorf("%s: %s %q", c.name, e.Code, e.Message)
		}
		var fields []string
		for _, v := range e.Details.FieldViolations {
			fields = append(fields, v.Field)
		}
		if strings.Join(fields, ",") != strings.Join(c.fields, ",") {
			t.Errorf("%s: поля %v", c.name, fields)
		}
		if b := string(mustJSON(e.Body())); strings.Contains(b, "select") || strings.Contains(b, "/var/www") || strings.Contains(b, "2010") {
			t.Errorf("%s: утечка в %s", c.name, b)
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := jsonMarshal(v)
	return b
}

func TestSanitize(t *testing.T) {
	in := "Не удалось: connect to db.infocom.lan:5432 (10.0.0.5) at https://api.sys.kg/v1?token=abc, файл /srv/app/x.php:12; SQLSTATE[23000]: select pin from users"
	out := Sanitize(in, 300)
	for _, leak := range []string{"infocom.lan", "10.0.0.5", "https://", "/srv/app", "SQLSTATE", "select"} {
		if strings.Contains(out, leak) {
			t.Errorf("осталось %q: %s", leak, out)
		}
	}
	if !strings.HasPrefix(out, "Не удалось") {
		t.Errorf("фраза пропала: %s", out)
	}
	if n := len([]rune(Sanitize(strings.Repeat("я", 500), 300))); n != 300 {
		t.Errorf("обрезка: %d", n)
	}
}

func TestFailureIn200(t *testing.T) {
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success": false, "message": "Лимит заявок исчерпан"}`))
	})
	cl.Failure = &FailureIn200{Field: "success", Equals: false}
	e := call(cl, Request{})
	if e == nil || e.Code != apierr.FailedPrecondition || !strings.Contains(e.Message, "Лимит") {
		t.Fatalf("ошибка в 200: %v", e)
	}
}

func TestRetries(t *testing.T) {
	var n atomic.Int32
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	if e := call(cl, Request{}); e != nil || n.Load() != 3 {
		t.Fatalf("чтение повторяется до 2 раз: %v, обращений %d", e, n.Load())
	}
	n.Store(0)
	if e := call(cl, Request{Method: "POST", Write: true}); e == nil || n.Load() != 1 {
		t.Fatalf("команда не повторяется: обращений %d", n.Load())
	}
	// 429 с долгим Retry-After — не ждём
	n.Store(0)
	cl = server(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
	})
	e := call(cl, Request{})
	if n.Load() != 1 || e.RetryAfter != 30*time.Second || !e.Retryable {
		t.Fatalf("429: обращений %d, %+v", n.Load(), e)
	}
	// 409 не повторяется
	n.Store(0)
	cl = server(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(409) })
	call(cl, Request{})
	if n.Load() != 1 {
		t.Fatalf("409 повторён: %d", n.Load())
	}
}

func TestNetwork(t *testing.T) {
	cl := &Client{BaseURL: "http://127.0.0.1:1", Retries: -1}
	if e := call(cl, Request{}); e.Code != apierr.Unavailable {
		t.Errorf("отказ соединения: %v", e)
	}
	slow := server(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(200 * time.Millisecond) })
	slow.Timeout, slow.Retries = 20*time.Millisecond, -1
	if e := call(slow, Request{}); e.Code != apierr.DeadlineExceeded {
		t.Errorf("тайм-аут: %v", e)
	}
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsSrv.Close()
	if e := call(&Client{BaseURL: tlsSrv.URL, Retries: -1}, Request{}); e.Code != apierr.Internal || e.Reason != apierr.ReasonUpstreamBadResponse {
		t.Errorf("сертификат: %v", e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (&Client{BaseURL: tlsSrv.URL}).Do(ctx, user, Request{})
	if apierr.As(err).Code != apierr.Cancelled {
		t.Errorf("отмена: %v", err)
	}
	big := server(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(make([]byte, 2048)) })
	big.MaxBody = 1024
	if e := call(big, Request{}); e.Reason != apierr.ReasonResultTooLarge {
		t.Errorf("большой ответ: %v", e)
	}
}

func TestAuthHeaders(t *testing.T) {
	var got http.Header
	cl := server(t, func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone(); _, _ = w.Write([]byte(`{}`)) })
	ctx := WithInbound(context.Background(), Inbound{RequestID: "req-1", Traceparent: "00-abc-def-01", AcceptLanguage: "ky"})

	_, _ = cl.Do(ctx, user, Request{})
	if got.Get("Authorization") != "Bearer tok" || got.Get("X-Request-Id") != "req-1" || got.Get("Traceparent") == "" || got.Get("Accept-Language") != "ky" {
		t.Errorf("forward: %v", got)
	}
	cl.Auth = OnBehalf{Token: "svc"}
	_, _ = cl.Do(ctx, user, Request{})
	if got.Get("Authorization") != "Bearer svc" || got.Get("X-Acting-User") != "7" {
		t.Errorf("on_behalf: %v", got)
	}
	cl.Auth = None{}
	_, _ = cl.Do(ctx, user, Request{})
	if got.Get("Authorization") != "" {
		t.Errorf("none: %v", got)
	}
	cl.Auth = Forward{}
	if e := call(cl, Request{}); e != nil {
		t.Error(e)
	}
	if _, err := cl.Do(ctx, caller.Caller{}, Request{}); apierr.As(err).Reason != apierr.ReasonTokenMissing {
		t.Errorf("forward без токена: %v", err)
	}
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
