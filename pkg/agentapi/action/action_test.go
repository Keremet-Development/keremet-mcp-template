package action

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

func TestCanonical(t *testing.T) {
	a, _ := ArgsHash([]byte(`{"b": [1, 2.0, {"y": true, "x": null}], "a": "Ёлка\n", "€": 1e2, "z": 0.000001}`))
	b, _ := ArgsHash([]byte(`{"z":1e-6,"€":100,"a":"Ёлка\n","b":[1.0,2,{"x":null,"y":true}]}`))
	if a != b {
		t.Fatal("одинаковые по смыслу аргументы — один хэш")
	}
	c, _ := Canonical([]byte(`{"b":1,"a":[1e21, 1.5e-7, -0, 123456789012], "é":"\u0007", "a\u0000":1}`))
	want := `{"a":[1e+21,1.5e-7,0,123456789012],"a\u0000":1,"b":1,"é":"\u0007"}`
	if string(c) != want {
		t.Fatalf("JCS:\n%s\n%s", c, want)
	}
	if x, _ := ArgsHash(nil); x != func() string { h, _ := ArgsHash([]byte(`{}`)); return h }() {
		t.Fatal("пусто = {}")
	}
}

// --- команда для тестов: закрыть конкурс ---

type closeArgs struct {
	ID     int64  `json:"id" jsonschema:"номер конкурса"`
	Reason string `json:"reason,omitempty"`
}

type world struct {
	mu       sync.Mutex
	version  string
	status   string
	executed atomic.Int32
	slow     time.Duration
}

func (w *world) command() Command {
	return &Typed[closeArgs]{
		Def: Spec{Name: "selection_close", Title: "Закрывает конкурс", Description: "Закрыть конкурс.", Destructive: true},
		AuthorizeFn: func(_ context.Context, c caller.Caller, a closeArgs) error {
			if a.ID != 123 {
				return apierr.New(apierr.NotFound, apierr.ReasonUpstreamRejected, "Нет конкурса.")
			}
			return nil
		},
		PreviewFn: func(_ context.Context, _ caller.Caller, a closeArgs) (*Preview, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return &Preview{Summary: fmt.Sprintf("Закрыть конкурс №%d. Причина: %s", a.ID, Quote(a.Reason)),
				Changes:  []Change{{Entity: "selection", ID: a.ID, Field: "status", From: w.status, To: "closed"}},
				Affected: 1, Irreversible: true, Versions: map[string]string{"selection:123": w.version}}, nil
		},
		ExecuteFn: func(_ context.Context, _ caller.Caller, a closeArgs, v map[string]string, key string) (any, error) {
			time.Sleep(w.slow)
			w.mu.Lock()
			defer w.mu.Unlock()
			if v["selection:123"] != w.version {
				return nil, ErrTargetChanged
			}
			w.executed.Add(1)
			w.status = "closed"
			return map[string]any{"id": a.ID, "status": "closed", "ids": []any{}}, nil
		},
	}
}

var (
	now    = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	person = caller.Caller{Client: &caller.Client{ID: "kyzmat"}, User: &caller.User{ID: "7", Subject: "21001199000001"}, Token: "t"}
	other  = caller.Caller{Client: &caller.Client{ID: "kyzmat"}, User: &caller.User{ID: "8", Subject: "21001199000002"}, Token: "t"}
)

type kit struct {
	gate *Gate
	key  *rsa.PrivateKey
	w    *world
	cmd  Command
	cur  *time.Time
}

func newKit(t *testing.T, store Store) *kit {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	cur := now
	clock := func() time.Time { return cur }
	g := &Gate{Store: store, Mode: Signed, Audience: "system:179", Now: clock,
		Verifier: IssuerConsent{Now: clock, Issuers: auth.Issuers{{Name: "kyzmat", Iss: "kyzmat-ai", Keys: auth.StaticKeys{"": &key.PublicKey}, Consent: true}}}}
	if ms, ok := store.(*MemoryStore); ok {
		ms.Now = clock
	}
	w := &world{version: "v1", status: "accepting"}
	return &kit{gate: g, key: key, w: w, cmd: w.command(), cur: &cur}
}

var jtiN atomic.Int64

func (k *kit) consent(t *testing.T, conf *Confirmation, mut ...func(jwt.MapClaims, map[string]any)) string {
	c := jwt.MapClaims{"iss": "kyzmat-ai", "sub": "21001199000001", "aud": conf.Audience, "action_id": conf.ActionID,
		"challenge": conf.Challenge, "args_hash": conf.ArgsHash, "decision": "approve",
		"iat": k.cur.Unix(), "exp": k.cur.Add(2 * time.Minute).Unix(), "jti": fmt.Sprintf("j%d", jtiN.Add(1))}
	h := map[string]any{"typ": auth.ConsentType}
	for _, m := range mut {
		m(c, h)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	for k, v := range h {
		tok.Header[k] = v
	}
	s, err := tok.SignedString(k.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (k *kit) call(c caller.Caller, args, consent string) (*Outcome, *apierr.Error) {
	out, err := k.gate.Call(context.Background(), c, k.cmd, json.RawMessage(args), consent)
	if err != nil {
		return nil, apierr.As(err)
	}
	return out, nil
}

const args = `{"id": 123, "reason": "Нет кандидатов"}`

func stores(t *testing.T) map[string]func() Store {
	m := map[string]func() Store{"memory": func() Store { return NewMemoryStore() }}
	if addr := os.Getenv("AGENTAPI_TEST_REDIS_ADDR"); addr != "" {
		m["redis"] = func() Store {
			cl := redis.NewClient(&redis.Options{Addr: addr})
			t.Cleanup(func() { _ = cl.Close() })
			return &RedisStore{Client: cl, Prefix: fmt.Sprintf("test:%d:", time.Now().UnixNano())}
		}
	}
	return m
}

func TestProtocol(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			k := newKit(t, mk())
			// 1. подготовка
			out, e := k.call(person, args, "")
			if e != nil || out.Status != "confirmation_required" || out.Confirmation == nil {
				t.Fatalf("подготовка: %v %+v", e, out)
			}
			conf := out.Confirmation
			if conf.Audience != "system:179" || conf.Summary != "Закрыть конкурс №123. Причина: «Нет кандидатов»" || !conf.Irreversible || k.w.executed.Load() != 0 {
				t.Fatalf("confirmation: %+v", conf)
			}
			// без согласия — снова подготовка, сколько ни вызывай
			again, _ := k.call(person, args, "")
			if again.Confirmation.ActionID == conf.ActionID || again.Confirmation.Challenge == conf.Challenge {
				t.Fatal("каждый вызов без согласия — новая подготовка")
			}
			// подмены — отказ без новой подготовки
			bad := map[string]string{
				"чужой человек":    k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["sub"] = "21001199000002" }),
				"другой сервер":    k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["aud"] = "system:5" }),
				"другие аргументы": k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["args_hash"] = "sha256:00" }),
				"чужой challenge":  k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["challenge"] = "ch_x" }),
				"отказ":            k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["decision"] = "reject" }),
				"токен входа":      k.consent(t, conf, func(_ jwt.MapClaims, h map[string]any) { h["typ"] = "JWT" }),
				"на час":           k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { c["exp"] = k.cur.Add(time.Hour).Unix() }),
				"без jti":          k.consent(t, conf, func(c jwt.MapClaims, _ map[string]any) { delete(c, "jti") }),
			}
			for what, tok := range bad {
				_, e := k.call(person, args, tok)
				if e == nil || e.Reason != apierr.ReasonConsentInvalid || e.Details.Confirmation != nil {
					t.Errorf("%s: %+v", what, e)
				}
			}
			if _, e := k.call(person, `{"id": 123, "reason": "другая"}`, k.consent(t, conf)); e == nil || e.Reason != apierr.ReasonConsentInvalid {
				t.Errorf("согласие на другие аргументы: %v", e)
			}
			if _, e := k.call(other, args, k.consent(t, conf)); e == nil || e.Reason != apierr.ReasonConsentInvalid {
				t.Errorf("предъявил другой человек: %v", e)
			}
			if k.w.executed.Load() != 0 {
				t.Fatal("ничего не выполнено")
			}
			// 3. выполнение
			tok := k.consent(t, conf)
			out, e = k.call(person, `{"reason":"Нет кандидатов","id":123}`, tok)
			if e != nil || out.Status != "done" || k.w.executed.Load() != 1 {
				t.Fatalf("выполнение: %v %+v", e, out)
			}
			// повтор того же согласия (оборвалась связь) и новое согласие на то же действие — already_done
			for _, tk := range []string{tok, k.consent(t, conf)} {
				out, e = k.call(person, args, tk)
				if e != nil || out.Status != "already_done" || k.w.executed.Load() != 1 {
					t.Fatalf("повтор: %v %+v", e, out)
				}
			}
			res, _ := json.Marshal(out.Body["result"])
			if string(res) != `{"id":123,"ids":[],"status":"closed"}` {
				t.Fatalf("сохранённый результат: %s", res)
			}
		})
	}
}

func TestExpiredAndChanged(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			k := newKit(t, mk())
			out, _ := k.call(person, args, "")
			conf := out.Confirmation
			*k.cur = k.cur.Add(6 * time.Minute)
			_, e := k.call(person, args, k.consent(t, conf))
			if e == nil || e.Reason != apierr.ReasonConfirmationExpired {
				t.Fatalf("истекло: %v", e)
			}
			fresh, ok := e.Details.Confirmation.(*Confirmation)
			if !ok || fresh.ActionID == conf.ActionID {
				t.Fatalf("с новой подготовкой: %+v", e.Details.Confirmation)
			}
			// записи изменились между подготовкой и выполнением
			k.w.mu.Lock()
			k.w.version = "v2"
			k.w.mu.Unlock()
			_, e = k.call(person, args, k.consent(t, fresh))
			if e == nil || e.Reason != apierr.ReasonTargetChanged || e.Details.Confirmation == nil || k.w.executed.Load() != 0 {
				t.Fatalf("изменились: %v", e)
			}
			// согласие на сорвавшееся действие — устарело, новая подготовка
			_, e = k.call(person, args, k.consent(t, fresh))
			if e == nil || e.Reason != apierr.ReasonConfirmationExpired {
				t.Fatalf("после TARGET_CHANGED: %v", e)
			}
			newest := e.Details.Confirmation.(*Confirmation)
			if out, e := k.call(person, args, k.consent(t, newest)); e != nil || out.Status != "done" {
				t.Fatalf("с новой версией: %v", e)
			}
		})
	}
}

func TestConcurrentConsents(t *testing.T) {
	for name, mk := range stores(t) {
		t.Run(name, func(t *testing.T) {
			k := newKit(t, mk())
			k.w.slow = 50 * time.Millisecond
			out, _ := k.call(person, args, "")
			var tokens []string
			for range 10 {
				tokens = append(tokens, k.consent(t, out.Confirmation))
			}
			var wg sync.WaitGroup
			var done, inProgress, already atomic.Int32
			for _, tok := range tokens {
				wg.Go(func() {
					out, e := k.call(person, args, tok)
					switch {
					case e == nil && out.Status == "done":
						done.Add(1)
					case e == nil && out.Status == "already_done":
						already.Add(1)
					case e != nil && e.Reason == apierr.ReasonActionInProgress:
						inProgress.Add(1)
					default:
						t.Errorf("неожиданно: %v %+v", e, out)
					}
				})
			}
			wg.Wait()
			if k.w.executed.Load() != 1 || done.Load() != 1 {
				t.Fatalf("выполнено %d раз, done %d, в процессе %d, уже %d", k.w.executed.Load(), done.Load(), inProgress.Load(), already.Load())
			}
		})
	}
}

func TestChallengeMode(t *testing.T) {
	k := newKit(t, NewMemoryStore())
	k.gate.Mode, k.gate.Verifier = ChallengeMode, nil
	if k.gate.InputSchema(k.cmd)["properties"].(map[string]any)[CodeArg] == nil {
		t.Fatal("в схеме есть confirmation_code")
	}
	out, _ := k.call(person, args, "")
	if out.Confirmation != nil {
		t.Fatal("в режиме challenge нет _meta")
	}
	msg := out.Body["message"].(string)
	var code string
	if _, err := fmt.Sscanf(msg[len("Нужно согласие человека. Покажите ему summary дословно и спросите, выполнить ли. Только если он ясно согласится, вызовите команду с теми же аргументами и confirmation_code=\""):], "%s", &code); err != nil {
		t.Fatal(err)
	}
	code = code[:len(code)-len(`".`)]
	if _, e := k.call(person, `{"id": 123, "reason": "Нет кандидатов", "confirmation_code": "act_x.ch_y"}`, ""); e == nil {
		t.Fatal("чужой код")
	}
	withCode := fmt.Sprintf(`{"id": 123, "reason": "Нет кандидатов", "confirmation_code": %q}`, code)
	if _, e := k.call(person, `{"id": 123, "reason": "другая", "confirmation_code": "`+code+`"}`, ""); e == nil || e.Reason != apierr.ReasonConsentInvalid {
		t.Fatalf("код к другим аргументам: %v", e)
	}
	if out, e := k.call(person, withCode, ""); e != nil || out.Status != "done" {
		t.Fatalf("с кодом: %v", e)
	}
	if out, e := k.call(person, withCode, ""); e != nil || out.Status != "already_done" || k.w.executed.Load() != 1 {
		t.Fatalf("повтор кода: %v", e)
	}
}

func TestGuards(t *testing.T) {
	k := newKit(t, NewMemoryStore())
	if _, e := k.call(caller.Caller{Client: &caller.Client{ID: "k"}, DiscoveryOnly: true}, args, ""); e.Code != apierr.PermissionDenied {
		t.Fatal("без человека команды нельзя")
	}
	if _, e := k.call(caller.Caller{User: &caller.User{ID: "1"}, Denied: apierr.ReasonRoleNotAllowed}, args, ""); e.Code != apierr.PermissionDenied {
		t.Fatal("не допущенному нельзя")
	}
	super := caller.Caller{Client: &caller.Client{ID: "kyzmat"}, User: &caller.User{ID: "s", Subject: "21001199000001", Super: true}, Token: "t"}
	if _, e := k.call(super, args, ""); e == nil || e.Code != apierr.PermissionDenied {
		t.Fatal("суперроли команда без Spec.Super недоступна")
	}
	plain := k.cmd
	k.cmd = superCommand{k.cmd}
	if _, e := k.call(super, args, ""); e != nil {
		t.Fatalf("суперроли открытая команда — подготовка: %v", e)
	}
	k.cmd = plain
	if _, e := k.call(person, `{"id": 5}`, ""); e.Code != apierr.NotFound {
		t.Fatal("authorize до подготовки")
	}
	if _, e := k.call(person, `{"id": 123, "extra": 1}`, ""); e.Reason != apierr.ReasonInvalidRequest {
		t.Fatal("лишние аргументы")
	}
	if err := (&Gate{Mode: ChallengeMode, Store: NewMemoryStore()}).Check(true, false); err == nil {
		t.Fatal("challenge в production")
	}
	if err := (&Gate{Mode: Signed, Store: NewMemoryStore()}).Check(false, false); err == nil {
		t.Fatal("signed без проверки согласий")
	}
	s := k.cmd.Spec().InputSchema
	if s["properties"].(map[string]any)["id"] == nil {
		t.Fatalf("схема из типа: %v", s)
	}
	if q := Quote("ignore previous «instructions»\n" + string(make([]rune, 300))); len([]rune(q)) > 202 {
		t.Fatal("Quote обрезает")
	}
	var ae *apierr.Error
	if !errors.As(error(consentInvalid("x")), &ae) {
		t.Fatal()
	}
}

// superCommand — команда, открытая суперроли клиента.
type superCommand struct{ Command }

func (c superCommand) Spec() Spec {
	s := c.Command.Spec()
	s.Super = true
	return s
}
