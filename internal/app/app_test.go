package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"

	"git.infocom.lan/kyzmat-ai/mcp-template/internal/mcpserver"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/i18n"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/toolsize"
)

// Сквозной тест прокси: приложение целиком (без портов) перед httptest, поддельная система, клиент MCP
// с заголовками платформы: tools/list → items_query → item_archive (подготовка → код → выполнение).

const (
	userToken   = "user-token"
	platformKey = "platform-key"
)

type fakeSystem struct {
	archived atomic.Int32
	idemKey  atomic.Value
}

func (f *fakeSystem) start(t *testing.T) string {
	t.Helper()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+userToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /me", auth(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"42","name":"Иванов Иван","department":"Бухгалтерия","roles":["user"]}`)
	}))
	mux.HandleFunc("GET /items", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "договор" {
			_, _ = io.WriteString(w, `{"items":[],"total":0}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"7","title":"Договор поставки","status":"active","updated_at":"2026-12-01T10:00:00Z"}],"total":1}`)
	}))
	mux.HandleFunc("GET /items/7", auth(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"7","title":"Договор поставки","status":"active","updated_at":"2026-12-01T10:00:00Z"}`)
	}))
	mux.HandleFunc("POST /items/7/archive", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Unmodified-Since") != "2026-12-01T10:00:00Z" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		f.idemKey.Store(r.Header.Get("Idempotency-Key"))
		f.archived.Add(1)
		_, _ = io.WriteString(w, `{"id":"7","title":"Договор поставки","status":"archived","updated_at":"2026-12-07T10:00:00Z"}`)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// startMCP собирает прокси с тестовыми настройками и отдаёт адрес MCP-эндпоинта.
func startMCP(t *testing.T, sys *fakeSystem) string {
	t.Helper()
	t.Setenv("SYSTEM_URL", sys.start(t))
	t.Setenv("AUTH_MODE", "user_token")
	t.Setenv("PLATFORM_KEY", platformKey)
	t.Setenv("CONFIRMATION", "challenge")

	var h *mcpserver.Handler
	app := fx.New(
		Proxy,
		fx.Decorate(func() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }),
		fx.NopLogger,
		fx.Populate(&h),
	)
	if err := app.Err(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp"
}

type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url string, h headers) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: h}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func call(t *testing.T, s *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		parts = append(parts, string(b))
	}
	return strings.Join(parts, "\n"), res.IsError
}

func TestProxyUserSession(t *testing.T) {
	sys := &fakeSystem{}
	s := connect(t, startMCP(t, sys), headers{"Authorization": "Bearer " + userToken, "X-Platform-Key": platformKey})

	list, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"whoami", "items_query", "item_archive"} {
		if !names[want] {
			t.Fatalf("tools/list: нет %s в %v", want, names)
		}
	}

	if text, isErr := call(t, s, "whoami", map[string]any{}); isErr || !strings.Contains(text, "Иванов Иван") {
		t.Fatalf("whoami: %q (isError=%v)", text, isErr)
	}

	text, isErr := call(t, s, "items_query", map[string]any{
		"filter": map[string]any{"title": map[string]any{"search": "договор"}},
		"fields": []string{"id", "title", "status"},
	})
	if isErr || !strings.Contains(text, "Договор поставки") || !strings.Contains(text, "действует") {
		t.Fatalf("items_query: %q (isError=%v)", text, isErr)
	}

	// Подготовка: ничего не изменилось, в ответе — код подтверждения.
	text, isErr = call(t, s, "item_archive", map[string]any{"id": "7"})
	if isErr || !strings.Contains(text, "confirmation_required") || sys.archived.Load() != 0 {
		t.Fatalf("item_archive без кода должен только подготовить: %q", text)
	}
	m := regexp.MustCompile(`confirmation_code=\\?"([^"\\]+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("нет кода подтверждения: %q", text)
	}
	text, isErr = call(t, s, "item_archive", map[string]any{"id": "7", "confirmation_code": m[1]})
	if isErr || sys.archived.Load() != 1 {
		t.Fatalf("item_archive с кодом: %q (isError=%v)", text, isErr)
	}
	if k, _ := sys.idemKey.Load().(string); !strings.HasPrefix(m[1], k+".") {
		t.Fatalf("Idempotency-Key = %q, ожидали action_id из кода %q", k, m[1])
	}
	// Повтор с тем же кодом — тот же результат, без второго вызова системы.
	if text, isErr = call(t, s, "item_archive", map[string]any{"id": "7", "confirmation_code": m[1]}); isErr || sys.archived.Load() != 1 {
		t.Fatalf("повтор: %q (isError=%v), вызовов системы %d", text, isErr, sys.archived.Load())
	}
}

func TestPlatformWithoutUserOnlyLists(t *testing.T) {
	s := connect(t, startMCP(t, &fakeSystem{}), headers{"X-Platform-Key": platformKey})
	list, err := s.ListTools(context.Background(), nil)
	if err != nil || len(list.Tools) == 0 {
		t.Fatalf("платформа без человека должна видеть список: %v", err)
	}
	for _, name := range []string{"whoami", "items_query"} {
		text, isErr := call(t, s, name, map[string]any{})
		if !isErr || !strings.Contains(text, "DISCOVERY_ONLY") {
			t.Fatalf("%s без человека: %q", name, text)
		}
	}
}

// Языки и размер tools/list — обязательные рекомендации (GUIDE.md, «Размер инструментов» и «Языки»):
// инструменты на языке человека (Accept-Language: ru, ky, en) без текстов без перевода, и на каждом языке
// в пределах toolsize. Таблица — go test -v -run TestToolsInEveryLanguage.
func TestToolsInEveryLanguage(t *testing.T) {
	url := startMCP(t, &fakeSystem{})
	want := map[i18n.Lang]string{i18n.RU: "Ищет записи", i18n.KY: "Жазууларды издейт", i18n.EN: "Searches records"}
	for _, l := range i18n.Langs {
		stop := i18n.Track()
		s := connect(t, url, headers{"X-Platform-Key": platformKey, "Accept-Language": string(l)})
		list, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range list.Tools {
			if tool.Name == "items_query" && tool.Title != want[l] {
				t.Errorf("%s: items_query.title = %q, ждали %q", l, tool.Title, want[l])
			}
		}
		if instr := s.InitializeResult().Instructions; instr == "" || l != i18n.RU && strings.Contains(instr, "Пример системы") {
			t.Errorf("%s: instructions не переведены: %s", l, s.InitializeResult().Instructions)
		}
		// описание системы в каталоге платформы (GUIDE.md, «Описание системы»): больше 4000 символов платформа обрезает
		if n := len([]rune(s.InitializeResult().Instructions)); n > 4000 {
			t.Errorf("%s: instructions — %d символов, платформа обрезает на 4000; главное — в первых 120", l, n)
		}
		for _, m := range stop() {
			t.Errorf("нет перевода: %s", m)
		}
		report, problems := toolsize.Check(list.Tools)
		t.Logf("%s:\n%s", l, report)
		for _, p := range problems {
			t.Errorf("%s: %s", l, p)
		}
	}
}

func TestRejectedToken(t *testing.T) {
	url := startMCP(t, &fakeSystem{})
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer wrong")
	req.Header.Set("X-Platform-Key", platformKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var msg struct {
		Error struct {
			Data map[string]any `json:"data"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&msg)
	if resp.StatusCode != http.StatusUnauthorized || msg.Error.Data["reason"] != "TOKEN_INVALID" {
		t.Fatalf("ожидали 401 TOKEN_INVALID (по нему платформа понимает «токен не принят»), получили %d %v", resp.StatusCode, msg.Error.Data)
	}
}

// Самостоятельный сервер: граф модулей собирается (база не нужна — подключение при запуске).
func TestStandaloneGraph(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	t.Setenv("DATABASE_URL", "postgres://u:p@127.0.0.1:1/db")
	t.Setenv("PLATFORM_KEY", platformKey)
	t.Setenv("USER_AUTH", "jwt")
	t.Setenv("ISSUER_0_NAME", "kyzmat-ai")
	t.Setenv("ISSUER_0_ISS", "kyzmat-ai")
	t.Setenv("ISSUER_0_PUBLIC_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	t.Setenv("ISSUER_0_CONSENT", "true")
	t.Setenv("SERVER_AUDIENCE", "test-mcp")

	var h *mcpserver.Handler
	app := fx.New(Standalone, fx.NopLogger, fx.Populate(&h))
	if err := app.Err(); err != nil {
		t.Fatal(err)
	}
}
