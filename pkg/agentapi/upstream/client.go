package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// FailureIn200 — признак ошибки в успешном ответе: {"success": false, "message": "…"}.
type FailureIn200 struct {
	// Field — ключ верхнего уровня (через точку — вложенный): "success", "status".
	Field string
	// Equals — значение, означающее ошибку: false, "error".
	Equals any
	// Code — что это для модели; пусто — FAILED_PRECONDITION.
	Code apierr.Code
}

// Client — клиент API системы. Нулевые поля — значения по умолчанию.
type Client struct {
	BaseURL string
	Auth    Auth
	// HTTP — свой клиент; редиректы всё равно не выполняются.
	HTTP *http.Client
	// Timeout одного обращения; 0 — 15 с.
	Timeout time.Duration
	// MaxBody — предел ответа; 0 — 10 МБ.
	MaxBody int64
	// Status — переопределения таблицы статусов.
	Status StatusMap
	// Parsers — разбор тел ошибок; nil — DefaultParsers.
	Parsers []Parser
	// Failure — признак ошибки в 200.
	Failure *FailureIn200
	// Retries — повторов чтения; -1 — без повторов, 0 — 2.
	Retries int
	// MaxRetryAfter — дольше Retry-After не ждём; 0 — 2 с.
	MaxRetryAfter time.Duration
	// UserAgent — по умолчанию "agentapi-proxy".
	UserAgent string

	sleep func(context.Context, time.Duration) error
}

// Request — обращение к системе.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	// Body — тело: []byte как есть или значение для JSON.
	Body   any
	Header http.Header
	// Write — команда (изменение): не повторяется, 412 — TARGET_CHANGED.
	Write bool
	// IdempotencyKey — система понимает Idempotency-Key: команду можно повторить при сетевой ошибке.
	IdempotencyKey string
}

// Response — успешный ответ.
type Response struct {
	Status    int
	Header    http.Header
	Body      []byte
	RequestID string
}

// JSON разбирает тело ответа; не JSON — UPSTREAM_BAD_RESPONSE.
func (r *Response) JSON(out any) error {
	if err := json.Unmarshal(r.Body, out); err != nil {
		return apierr.New(apierr.Unknown, apierr.ReasonUpstreamBadResponse, "Система ответила не в ожидаемом формате.").
			WithUpstream(r.Status, r.RequestID).WithCause(err)
	}
	return nil
}

// Get — GET с разбором JSON в out.
func (c *Client) Get(ctx context.Context, cl caller.Caller, path string, q url.Values, out any) error {
	res, err := c.Do(ctx, cl, Request{Method: http.MethodGet, Path: path, Query: q})
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return res.JSON(out)
}

// Do выполняет обращение. Ошибка — всегда *apierr.Error.
func (c *Client) Do(ctx context.Context, cl caller.Caller, r Request) (*Response, error) {
	retries := c.Retries
	switch {
	case retries == 0:
		retries = 2
	case retries < 0:
		retries = 0
	}
	maxWait := c.MaxRetryAfter
	if maxWait == 0 {
		maxWait = 2 * time.Second
	}
	safe := r.Method == "" || r.Method == http.MethodGet || r.Method == http.MethodHead
	for attempt := 0; ; attempt++ {
		res, err, sent := c.once(ctx, cl, r)
		if err == nil {
			return res, nil
		}
		// повторяем чтение; команду — только если до системы не дошло и у неё есть ключ идемпотентности
		retry := attempt < retries && retryable(err, maxWait) && (safe && !r.Write || !sent && r.IdempotencyKey != "")
		wait := backoff(attempt)
		if err.RetryAfter > 0 {
			wait = err.RetryAfter
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			retry = false
		}
		if !retry {
			return nil, err
		}
		if serr := c.wait(ctx, wait); serr != nil {
			return nil, err
		}
	}
}

// retryable — что сервер повторяет сам (errors.md, раздел 6): недоступность и тайм-аут; перегрузку — только
// если система сказала, когда повторить, и это скоро.
func retryable(e *apierr.Error, maxWait time.Duration) bool {
	switch e.Code {
	case apierr.Unavailable, apierr.DeadlineExceeded:
		return e.RetryAfter <= maxWait
	case apierr.ResourceExhausted:
		return e.Reason == apierr.ReasonRateLimited && e.RetryAfter > 0 && e.RetryAfter <= maxWait
	}
	return false
}

func backoff(attempt int) time.Duration {
	base := 200 * time.Millisecond << attempt
	return base/2 + time.Duration(rand.Int64N(int64(base)))
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) httpClient() *http.Client {
	base := c.HTTP
	if base == nil {
		base = &http.Client{}
	}
	cp := *base
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

// once — одно обращение. sent — ответ системы получен (до системы дошло).
func (c *Client) once(ctx context.Context, cl caller.Caller, r Request) (*Response, *apierr.Error, bool) {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	u := strings.TrimRight(c.BaseURL, "/") + "/" + strings.TrimLeft(r.Path, "/")
	if len(r.Query) > 0 {
		u += "?" + r.Query.Encode()
	}
	var body io.Reader
	contentType := ""
	switch b := r.Body.(type) {
	case nil:
	case []byte:
		body = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, apierr.New(apierr.Internal, apierr.ReasonInternalError, "Не удалось собрать запрос к системе.").WithCause(err), false
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, apierr.New(apierr.Internal, apierr.ReasonInternalError, "Неверный адрес системы в настройках.").WithCause(err), false
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Accept", "application/json, application/problem+json;q=0.9, */*;q=0.1")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	ua := c.UserAgent
	if ua == "" {
		ua = "agentapi-proxy"
	}
	req.Header.Set("User-Agent", ua)
	in := InboundFrom(ctx)
	if in.RequestID == "" {
		in.RequestID = NewRequestID()
	}
	req.Header.Set("X-Request-Id", in.RequestID)
	if in.Traceparent != "" {
		req.Header.Set("Traceparent", in.Traceparent)
	}
	if in.AcceptLanguage != "" {
		req.Header.Set("Accept-Language", in.AcceptLanguage)
	}
	if r.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", r.IdempotencyKey)
	}
	auth := c.Auth
	if auth == nil {
		auth = None{}
	}
	if err := auth.Apply(req, cl); err != nil {
		return nil, apierr.As(err), false
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, networkError(ctx, err), false
	}
	defer resp.Body.Close()
	limit := c.MaxBody
	if limit == 0 {
		limit = 10 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	rid := firstNonEmpty(resp.Header.Get("X-Request-Id"), resp.Header.Get("X-Correlation-Id"))
	if err != nil {
		return nil, apierr.New(apierr.Unknown, apierr.ReasonUpstreamBadResponse, "Ответ системы оборвался.").
			WithUpstream(resp.StatusCode, rid).WithCause(err), true
	}
	if int64(len(raw)) > limit {
		return nil, apierr.New(apierr.ResourceExhausted, apierr.ReasonResultTooLarge,
			"Система вернула слишком большой ответ.").WithRetry(false, 0).WithHint("Сузьте запрос.").
			WithUpstream(resp.StatusCode, rid), true
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if e := c.failureIn200(ct, raw, resp.StatusCode, rid); e != nil {
			return nil, e, true
		}
		return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw, RequestID: rid}, nil, true
	}
	return nil, c.statusError(resp.StatusCode, resp.Header, ct, raw, rid, r.Write), true
}

func (c *Client) failureIn200(ct string, raw []byte, status int, rid string) *apierr.Error {
	if c.Failure == nil {
		return nil
	}
	m, ok := object(ct, raw)
	if !ok {
		return nil
	}
	var cur any = m
	for part := range strings.SplitSeq(c.Failure.Field, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[part]
	}
	if fmt.Sprint(cur) != fmt.Sprint(c.Failure.Equals) {
		return nil
	}
	code := c.Failure.Code
	if code == "" {
		code = apierr.FailedPrecondition
	}
	p := c.parse(ct, raw)
	return c.build(Mapping{Code: code, Reason: apierr.ReasonUpstreamRejected}, p, status, rid, 0)
}

func (c *Client) parse(ct string, raw []byte) Parsed {
	parsers := c.Parsers
	if parsers == nil {
		parsers = DefaultParsers()
	}
	for _, p := range parsers {
		if out, ok := p.Parse(ct, raw); ok {
			return out
		}
	}
	return Parsed{}
}

func (c *Client) statusError(status int, h http.Header, ct string, raw []byte, rid string, write bool) *apierr.Error {
	auth := c.Auth
	if auth == nil {
		auth = None{}
	}
	m, ok := c.Status[status]
	if !ok {
		m = DefaultStatus(status, auth.UserToken(), write)
	}
	p := c.parse(ct, raw)
	// 409 «уже существует»
	if status == http.StatusConflict && !ok && looksAlreadyExists(p) {
		m.Code = apierr.AlreadyExists
	}
	return c.build(m, p, status, rid, retryAfter(h.Get("Retry-After")))
}

func (c *Client) build(m Mapping, p Parsed, status int, rid string, after time.Duration) *apierr.Error {
	msg := m.Message
	sys := Sanitize(p.Message, 300)
	switch {
	case msg == "" && sys != "":
		msg = "Система: " + sys
	case msg == "":
		msg = defaultMessage(m.Code)
	case sys != "" && m.Code != apierr.Internal:
		msg += " Система: " + sys
	}
	e := apierr.New(m.Code, m.Reason, msg).WithUpstream(status, Sanitize(rid, 64))
	for _, v := range p.Violations {
		e.WithViolation(Sanitize(v.Field, 100), Sanitize(v.Description, 300))
	}
	if after > 0 {
		e.WithRetry(true, after)
	}
	return e
}

func looksAlreadyExists(p Parsed) bool {
	s := strings.ToLower(p.Code + " " + p.Message)
	for _, w := range []string{"already_exists", "already exists", "duplicate", "уже существует", "дубликат"} {
		if strings.Contains(s, w) {
			return true
		}
	}
	return p.GRPC != nil && *p.GRPC == apierr.AlreadyExists
}

func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// networkError — ошибка до получения ответа (errors.md, «Сеть»).
func networkError(ctx context.Context, err error) *apierr.Error {
	var (
		cert   *tls.CertificateVerificationError
		ua     x509.UnknownAuthorityError
		host   x509.HostnameError
		inv    x509.CertificateInvalidError
		netErr net.Error
	)
	switch {
	case errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.DeadlineExceeded):
		return apierr.New(apierr.Cancelled, apierr.ReasonCancelled, "Запрос отменён.").WithCause(err)
	case errors.As(err, &cert), errors.As(err, &ua), errors.As(err, &host), errors.As(err, &inv):
		return apierr.New(apierr.Internal, apierr.ReasonUpstreamBadResponse,
			"Сертификат системы не прошёл проверку: ошибка настройки сервера.").WithRetry(false, 0).WithCause(err)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return apierr.New(apierr.DeadlineExceeded, apierr.ReasonUpstreamTimeout, "Система не ответила вовремя.").
			WithRetry(true, 0).WithCause(err)
	}
	return apierr.New(apierr.Unavailable, apierr.ReasonUpstreamUnavailable, "Система недоступна.").
		WithRetry(true, 0).WithCause(err)
}
