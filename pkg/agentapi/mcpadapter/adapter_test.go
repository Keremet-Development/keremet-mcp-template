package mcpadapter_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/action"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/expr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/mcpadapter"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/policy"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/query"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/schema"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/source/memsource"
)

type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type closeArgs struct {
	ID int64 `json:"id"`
}

func setup(t *testing.T) (url string, sign func(sub string, roles []any) string, key *rsa.PrivateKey) {
	key, _ = rsa.GenerateKey(rand.Reader, 2048)
	store := memsource.New(memsource.Full())
	store.Put("selection", expr.Record{"id": int64(1), "title": "Главный специалист", "pin": "x"})
	reg := schema.NewRegistry().Add(
		&schema.Entity{Name: "selection", Tool: "selections_query", Title: "Ищет конкурсы", Description: "Конкурсы.", Key: "id", Source: store,
			Fields: []schema.Field{{Name: "id", Type: schema.Integer, Filterable: true, Sortable: true}, {Name: "title", Type: schema.String},
				{Name: "pin", Type: schema.String, Classification: schema.DSP}}},
		&schema.Entity{Name: "audit", Tool: "audit_query", Title: "Журнал", Description: "Журнал.", Key: "id", Source: store,
			Access: policy.ByRole("2"), Fields: []schema.Field{{Name: "id", Type: schema.Integer}}},
	)
	eng, err := query.NewEngine(reg, []byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	issuers := auth.Issuers{{Name: "kyzmat", Iss: "kyzmat-ai", Keys: auth.StaticKeys{"": &key.PublicKey}, Consent: true,
		Roles: auth.KyzmatRoles{SystemID: "179", Allowed: []string{"1", "2"}}}}
	gate := &action.Gate{Store: action.NewMemoryStore(), Mode: action.Signed, Audience: "system:179",
		Verifier: action.IssuerConsent{Issuers: issuers}}
	cmd := &action.Typed[closeArgs]{
		Def: action.Spec{Name: "selection_close", Title: "Закрывает конкурс", Description: "Закрыть конкурс."},
		PreviewFn: func(_ context.Context, _ caller.Caller, a closeArgs) (*action.Preview, error) {
			return &action.Preview{Summary: "Закрыть конкурс №1.", Affected: 1}, nil
		},
		ExecuteFn: func(_ context.Context, _ caller.Caller, a closeArgs, _ map[string]string, _ string) (any, error) {
			return map[string]any{"id": a.ID, "status": "closed"}, nil
		},
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	ad := &mcpadapter.Adapter{Engine: eng, Gate: gate, Commands: []action.Command{cmd}, Metrics: prometheus.NewRegistry()}
	if err := ad.Register(srv); err != nil {
		t.Fatal(err)
	}
	guard := &auth.Guard{Client: auth.ClientKeys{{ID: "kyzmat", Key: "pk"}}, User: &auth.JWTUser{Issuers: issuers}}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	hs := httptest.NewServer(guard.Wrap(h))
	t.Cleanup(hs.Close)
	sign = func(sub string, roles []any) string {
		tok, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "kyzmat-ai", "sub": sub, "roles": roles,
			"exp": time.Now().Add(time.Hour).Unix()}).SignedString(key)
		return tok
	}
	return hs.URL, sign, key
}

func connect(t *testing.T, url string, h headers) *mcp.ClientSession {
	c := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: h}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func names(t *testing.T, s *mcp.ClientSession) []string {
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	slices.Sort(out)
	return out
}

func errReason(r *mcp.CallToolResult) string {
	var body struct {
		Error struct{ Reason string } `json:"error"`
	}
	b, _ := json.Marshal(r.StructuredContent)
	_ = json.Unmarshal(b, &body)
	return body.Error.Reason
}

func TestEndToEnd(t *testing.T) {
	url, sign, key := setup(t)
	ctx := context.Background()
	role := func(id int) []any { return []any{map[string]any{"system_id": 179, "role_id": id}} }

	platform := connect(t, url, headers{"Authorization": "Bearer pk"})
	if got := names(t, platform); !slices.Equal(got, []string{"audit_query", "selection_close", "selections_query"}) {
		t.Fatalf("платформа без человека видит всё: %v", got)
	}
	r, err := platform.CallTool(ctx, &mcp.CallToolParams{Name: "selections_query", Arguments: map[string]any{}})
	if err != nil || !r.IsError || errReason(r) != apierr.ReasonDiscoveryOnly {
		t.Fatalf("без человека вызывать нельзя: %v %+v", err, r)
	}

	user := connect(t, url, headers{"X-Platform-Key": "pk", "Authorization": "Bearer " + sign("21001199000001", role(1))})
	if got := names(t, user); !slices.Equal(got, []string{"selection_close", "selections_query"}) {
		t.Fatalf("журнал — только роли 2: %v", got)
	}
	r, err = user.CallTool(ctx, &mcp.CallToolParams{Name: "selections_query", Arguments: map[string]any{"fields": []string{"title", "pin"}}})
	if err != nil || r.IsError || r.Meta["classification"] != "dsp" {
		t.Fatalf("запрос и гриф: %v %+v", err, r)
	}
	if !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "Главный специалист") {
		t.Fatalf("ответ: %+v", r.Content)
	}
	r, _ = user.CallTool(ctx, &mcp.CallToolParams{Name: "selections_query", Arguments: map[string]any{"fields": []string{"titel"}}})
	if !r.IsError || errReason(r) != apierr.ReasonUnknownField {
		t.Fatalf("ошибка аргументов — isError: %+v", r)
	}

	// запись: подготовка → согласие в params._meta → выполнено
	r, _ = user.CallTool(ctx, &mcp.CallToolParams{Name: "selection_close", Arguments: map[string]any{"id": 1}})
	raw, _ := json.Marshal(r.Meta[action.MetaConfirmation])
	var conf action.Confirmation
	if r.IsError || json.Unmarshal(raw, &conf) != nil || conf.ActionID == "" {
		t.Fatalf("подготовка: %+v", r)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "kyzmat-ai", "sub": "21001199000001", "aud": conf.Audience,
		"action_id": conf.ActionID, "challenge": conf.Challenge, "args_hash": conf.ArgsHash, "decision": "approve",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "jti": "j1"})
	tok.Header["typ"] = auth.ConsentType
	consent, _ := tok.SignedString(key)
	r, _ = user.CallTool(ctx, &mcp.CallToolParams{Name: "selection_close", Arguments: map[string]any{"id": 1},
		Meta: mcp.Meta{action.MetaConsent: consent}})
	if r.IsError || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, `"status":"done"`) {
		t.Fatalf("выполнение: %+v", r.Content[0])
	}

	denied := connect(t, url, headers{"X-Platform-Key": "pk", "Authorization": "Bearer " + sign("21001199000003", role(9))})
	if got := names(t, denied); len(got) != 0 {
		t.Fatalf("не допущенному — пустой список: %v", got)
	}
	r, _ = denied.CallTool(ctx, &mcp.CallToolParams{Name: "selections_query", Arguments: map[string]any{}})
	if !r.IsError || errReason(r) != apierr.ReasonRoleNotAllowed {
		t.Fatalf("не допущенному — отказ: %+v", r)
	}
}
