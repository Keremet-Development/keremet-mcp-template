package action

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/apierr"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/auth"
	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// Ключи _meta (префикс kg.infocom).
const (
	MetaConfirmation = "kg.infocom/confirmation"
	MetaConsent      = "kg.infocom/consent"
)

// Mode — режим подтверждения (CONFIRMATION).
type Mode string

const (
	// Signed — согласие подписывает чат. По умолчанию.
	Signed Mode = "signed"
	// ChallengeMode — модель передаёт confirmation_code, полученный от человека в чате. От prompt injection не защищает.
	ChallengeMode Mode = "challenge"
	// Disabled — команды не регистрируются.
	Disabled Mode = "disabled"
)

// CodeArg — аргумент с кодом подтверждения в режиме challenge.
const CodeArg = "confirmation_code"

// Confirmation — то, что уходит в _meta["kg.infocom/confirmation"] и что чат показывает человеку.
type Confirmation struct {
	Version      int       `json:"version"`
	ActionID     string    `json:"action_id"`
	Challenge    string    `json:"challenge"`
	ArgsHash     string    `json:"args_hash"`
	Audience     string    `json:"audience"`
	Tool         string    `json:"tool"`
	Summary      string    `json:"summary"`
	Changes      []Change  `json:"changes,omitempty"`
	Affected     int       `json:"affected"`
	Irreversible bool      `json:"irreversible"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// Outcome — успешный ответ команды (не ошибка).
type Outcome struct {
	// Status — confirmation_required, done, already_done.
	Status string
	// Body — structuredContent.
	Body map[string]any
	// Confirmation — для _meta (только confirmation_required в режиме signed).
	Confirmation *Confirmation
}

// Event — запись журнала действий (значения аргументов не пишутся — только хэш).
type Event struct {
	Name     string // prepared, consent_rejected, executed, failed, replayed, expired
	ActionID string
	JTI      string
	Tool     string
	ArgsHash string
	ClientID string
	UserID   string
	Reason   string
}

// Gate — протокол подтверждения для всех команд сервера.
type Gate struct {
	Store    Store
	Verifier ConsentVerifier
	// Audience — SERVER_AUDIENCE: кому адресовано согласие (system:179 или адрес сервера).
	Audience string
	Mode     Mode
	// TTL ожидания согласия; 0 — 5 минут.
	TTL time.Duration
	// ResultTTL — сколько хранить результат (для already_done); 0 — 24 ч.
	ResultTTL time.Duration
	// MaxConsentAge — exp - iat согласия; 0 — 2 минуты.
	MaxConsentAge time.Duration
	// MaxChanges — сколько изменений показывать; 0 — 50.
	MaxChanges int
	Now        func() time.Time
	Audit      func(ctx context.Context, e Event)
}

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Gate) audit(ctx context.Context, e Event) {
	if g.Audit != nil {
		g.Audit(ctx, e)
	}
}

func dur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func random(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// subject — кто вызывает для согласия: sub токена, иначе id из /me системы.
func subject(c caller.Caller) string {
	if s := c.Subject(); s != "" {
		return s
	}
	return c.UserID()
}

// InputSchema — схема команды с учётом режима (в challenge — необязательный confirmation_code).
func (g *Gate) InputSchema(cmd Command) map[string]any {
	s := cmd.Spec().InputSchema
	if s == nil {
		s = map[string]any{"type": "object"}
	}
	if g.Mode != ChallengeMode {
		return s
	}
	b, _ := json.Marshal(s)
	var cp map[string]any
	_ = json.Unmarshal(b, &cp)
	props, _ := cp["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		cp["properties"] = props
	}
	props[CodeArg] = map[string]any{"type": "string",
		"description": "Код подтверждения: только если человек сам подтвердил действие в чате. Первый вызов — без него."}
	return cp
}

// Call — вызов команды. consent — params._meta["kg.infocom/consent"] (пусто — нет).
func (g *Gate) Call(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, consent string) (*Outcome, error) {
	if !c.CanCall() || c.User == nil {
		return nil, apierr.New(apierr.PermissionDenied, apierr.ReasonRouteForbidden, "Команды выполняются только от имени вошедшего человека.").
			WithRetry(false, 0)
	}
	if c.IsSuper() && !cmd.Spec().Super {
		return nil, apierr.New(apierr.PermissionDenied, apierr.ReasonRouteForbidden, "Эта команда недоступна суперроли Kyzmat AI.").
			WithRetry(false, 0)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	code := ""
	if g.Mode == ChallengeMode {
		var err error
		if args, code, err = extractCode(args); err != nil {
			return nil, err
		}
	}
	hash, err := ArgsHash(args)
	if err != nil {
		return nil, apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidRequest, "Аргументы — не JSON.").WithRetry(false, 0)
	}
	if err := cmd.Authorize(ctx, c, args); err != nil {
		return nil, apierr.As(err)
	}
	switch {
	case g.Mode == Signed && consent != "":
		return g.execSigned(ctx, c, cmd, args, hash, consent)
	case g.Mode == ChallengeMode && code != "":
		return g.execCode(ctx, c, cmd, args, hash, code)
	}
	return g.prepare(ctx, c, cmd, args, hash)
}

func extractCode(args json.RawMessage) (json.RawMessage, string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return args, "", nil
	}
	raw, ok := m[CodeArg]
	if !ok {
		return args, "", nil
	}
	var code string
	if err := json.Unmarshal(raw, &code); err != nil {
		return nil, "", apierr.New(apierr.InvalidArgument, apierr.ReasonInvalidValue, CodeArg+" — строка.").WithRetry(false, 0)
	}
	delete(m, CodeArg)
	out, _ := json.Marshal(m)
	return out, code, nil
}

// prepare — шаг 1: последствия и ожидающее действие.
func (g *Gate) prepare(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash string) (*Outcome, error) {
	conf, err := g.newConfirmation(ctx, c, cmd, args, hash)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"status":     "confirmation_required",
		"summary":    conf.Summary,
		"expires_at": conf.ExpiresAt.UTC().Format(time.RFC3339),
	}
	out := &Outcome{Status: "confirmation_required", Body: body}
	if g.Mode == ChallengeMode {
		body["message"] = "Нужно согласие человека. Покажите ему summary дословно и спросите, выполнить ли. Только если он ясно " +
			"согласится, вызовите команду с теми же аргументами и " + CodeArg + "=\"" + conf.ActionID + "." + conf.Challenge +
			"\". Код одноразовый; без согласия человека его не используйте."
	} else {
		body["message"] = "Нужно подтверждение человека. Он увидит запрос в интерфейсе. Не вызывайте команду повторно — результат придёт сам."
		out.Confirmation = conf
	}
	return out, nil
}

func (g *Gate) newConfirmation(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash string) (*Confirmation, error) {
	pv, err := cmd.Preview(ctx, c, args)
	if err != nil {
		return nil, apierr.As(err)
	}
	maxChanges := g.MaxChanges
	if maxChanges == 0 {
		maxChanges = 50
	}
	changes := pv.Changes
	if len(changes) > maxChanges {
		changes = changes[:maxChanges]
	}
	exp := g.now().Add(dur(g.TTL, 5*time.Minute)).Truncate(time.Second)
	p := &PendingAction{
		ActionID: random("act_"), Tool: cmd.Spec().Name, ArgsHash: hash, Subject: subject(c), ClientID: c.ClientID(),
		Challenge: random("ch_"), Versions: pv.Versions, Summary: clip(strings.TrimSpace(pv.Summary), 500), Changes: changes,
		Affected: pv.Affected, Irreversible: pv.Irreversible, ExpiresAt: exp, State: Pending,
	}
	// ключ живёт дольше ожидания: истёкшее действие отличаем от чужого
	if err := g.Store.Save(ctx, p, dur(g.TTL, 5*time.Minute)+time.Minute); err != nil {
		return nil, apierr.New(apierr.Unavailable, apierr.ReasonInternalError, "Хранилище подтверждений недоступно.").WithCause(err)
	}
	g.audit(ctx, Event{Name: "prepared", ActionID: p.ActionID, Tool: p.Tool, ArgsHash: hash, ClientID: c.ClientID(), UserID: c.UserID()})
	return &Confirmation{Version: 1, ActionID: p.ActionID, Challenge: p.Challenge, ArgsHash: hash, Audience: g.Audience,
		Tool: p.Tool, Summary: p.Summary, Changes: p.Changes, Affected: p.Affected, Irreversible: p.Irreversible, ExpiresAt: exp}, nil
}

// reprepare — ошибка с новой подготовкой: снова нужен человек (новый challenge — не разрешение).
func (g *Gate) reprepare(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash string, e *apierr.Error) error {
	conf, err := g.newConfirmation(ctx, c, cmd, args, hash)
	if err != nil {
		return err
	}
	if g.Mode == ChallengeMode {
		e.WithHint("Действие подготовлено заново: покажите человеку новый summary и спросите снова. Новый код: " +
			conf.ActionID + "." + conf.Challenge + " — только после его согласия.")
		e.WithConfirmation(map[string]any{"summary": conf.Summary, "expires_at": conf.ExpiresAt})
		return e
	}
	return e.WithHint("Действие подготовлено заново, человек увидит новый запрос. Не вызывайте команду повторно.").WithConfirmation(conf)
}

func (g *Gate) reject(ctx context.Context, c caller.Caller, cmd Command, hash, jti, reason string) error {
	g.audit(ctx, Event{Name: "consent_rejected", Tool: cmd.Spec().Name, ArgsHash: hash, JTI: jti, ClientID: c.ClientID(),
		UserID: c.UserID(), Reason: reason})
	return consentInvalid(reason)
}

func (g *Gate) execSigned(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash, token string) (*Outcome, error) {
	if len(token) > 8192 {
		return nil, g.reject(ctx, c, cmd, hash, "", "слишком длинное")
	}
	con, err := g.Verifier.Verify(ctx, c, token)
	if err != nil {
		var ae *apierr.Error
		if errors.As(err, &ae) {
			return nil, g.reject(ctx, c, cmd, hash, "", ae.Message)
		}
		return nil, apierr.New(apierr.Unavailable, apierr.ReasonUpstreamUnavailable, "Проверка согласия недоступна.").WithCause(err)
	}
	now := g.now()
	switch {
	case con.Decision != "approve":
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "решение не approve")
	case con.Subject == "" || con.Subject != subject(c):
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "подписано за другого человека")
	case g.Audience == "" || !slices.Contains(con.Audience, g.Audience):
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "адресовано другому серверу")
	case con.JTI == "":
		return nil, g.reject(ctx, c, cmd, hash, "", "нет jti")
	case con.ExpiresAt.IsZero() || con.IssuedAt.IsZero() || con.ExpiresAt.Sub(con.IssuedAt) > dur(g.MaxConsentAge, 2*time.Minute)+auth.Leeway:
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "срок согласия слишком длинный")
	case now.After(con.ExpiresAt.Add(auth.Leeway)):
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "срок согласия истёк")
	}
	p, err := g.Store.Get(ctx, con.ActionID)
	if err != nil {
		return nil, apierr.New(apierr.Unavailable, apierr.ReasonInternalError, "Хранилище подтверждений недоступно.").WithCause(err)
	}
	if p == nil {
		g.audit(ctx, Event{Name: "expired", ActionID: con.ActionID, JTI: con.JTI, Tool: cmd.Spec().Name, ArgsHash: hash, ClientID: c.ClientID(), UserID: c.UserID()})
		return nil, g.reprepare(ctx, c, cmd, args, hash, expired())
	}
	if p.State == Pending && !now.Before(p.ExpiresAt) {
		g.audit(ctx, Event{Name: "expired", ActionID: p.ActionID, JTI: con.JTI, Tool: p.Tool, ArgsHash: hash, ClientID: c.ClientID(), UserID: c.UserID()})
		return nil, g.reprepare(ctx, c, cmd, args, hash, expired())
	}
	switch {
	case p.Tool != cmd.Spec().Name || p.Subject != subject(c) || p.ClientID != c.ClientID():
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "действие готовил другой вызов")
	case con.ArgsHash != p.ArgsHash || p.ArgsHash != hash:
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "аргументы не те, на которые дано согласие")
	case subtle.ConstantTimeCompare([]byte(con.Challenge), []byte(p.Challenge)) != 1:
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "challenge не совпадает")
	case con.ExpiresAt.After(p.ExpiresAt.Add(auth.Leeway)):
		return nil, g.reject(ctx, c, cmd, hash, con.JTI, "согласие длиннее ожидания")
	}
	// повтор того же согласия после выполнения (оборвалась связь) — already_done, а не отказ
	if p.State == Pending {
		first, err := g.Store.UseOnce(ctx, con.JTI, con.ExpiresAt.Add(auth.Leeway))
		if err != nil {
			return nil, apierr.New(apierr.Unavailable, apierr.ReasonInternalError, "Хранилище подтверждений недоступно.").WithCause(err)
		}
		if !first {
			return nil, g.reject(ctx, c, cmd, hash, con.JTI, "согласие уже использовано")
		}
	}
	return g.run(ctx, c, cmd, args, hash, p, con.JTI)
}

func (g *Gate) execCode(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash, code string) (*Outcome, error) {
	id, ch, ok := strings.Cut(code, ".")
	if !ok {
		return nil, g.reject(ctx, c, cmd, hash, "", "код подтверждения испорчен")
	}
	p, err := g.Store.Get(ctx, id)
	if err != nil {
		return nil, apierr.New(apierr.Unavailable, apierr.ReasonInternalError, "Хранилище подтверждений недоступно.").WithCause(err)
	}
	if p == nil {
		return nil, g.reprepare(ctx, c, cmd, args, hash, expired())
	}
	switch {
	case p.Tool != cmd.Spec().Name || p.Subject != subject(c) || p.ClientID != c.ClientID():
		return nil, g.reject(ctx, c, cmd, hash, "", "действие готовил другой вызов")
	case p.ArgsHash != hash:
		return nil, g.reject(ctx, c, cmd, hash, "", "аргументы не те, что были подготовлены")
	case subtle.ConstantTimeCompare([]byte(ch), []byte(p.Challenge)) != 1:
		return nil, g.reject(ctx, c, cmd, hash, "", "код подтверждения не совпадает")
	}
	return g.run(ctx, c, cmd, args, hash, p, "")
}

func expired() *apierr.Error {
	return apierr.New(apierr.FailedPrecondition, apierr.ReasonConfirmationExpired, "Подтверждение устарело.").WithRetry(false, 0)
}

// run — шаги 7–10: состояние, атомарный захват, выполнение один раз.
func (g *Gate) run(ctx context.Context, c caller.Caller, cmd Command, args json.RawMessage, hash string, p *PendingAction, jti string) (*Outcome, error) {
	ev := Event{ActionID: p.ActionID, JTI: jti, Tool: p.Tool, ArgsHash: hash, ClientID: c.ClientID(), UserID: c.UserID()}
	if p.State == Pending && !g.now().Before(p.ExpiresAt) {
		ev.Name = "expired"
		g.audit(ctx, ev)
		return nil, g.reprepare(ctx, c, cmd, args, hash, expired())
	}
	claimed := false
	if p.State == Pending {
		var err error
		if claimed, err = g.Store.Claim(ctx, p.ActionID); err != nil {
			return nil, apierr.New(apierr.Unavailable, apierr.ReasonInternalError, "Хранилище подтверждений недоступно.").WithCause(err)
		}
		if !claimed { // кто-то успел раньше: смотрим, что теперь
			if cur, err := g.Store.Get(ctx, p.ActionID); err == nil && cur != nil {
				p = cur
			}
		}
	}
	if !claimed {
		switch p.State {
		case Done:
			ev.Name = "replayed"
			g.audit(ctx, ev)
			return &Outcome{Status: "already_done", Body: map[string]any{"status": "already_done", "action_id": p.ActionID,
				"message": "Действие уже выполнено раньше, повторно не выполнялось.", "result": p.Result}}, nil
		case Executing, Pending:
			return nil, apierr.New(apierr.Aborted, apierr.ReasonActionInProgress, "Действие выполняется: запросите результат позже.").
				WithRetry(true, 2*time.Second)
		}
		return nil, g.reprepare(ctx, c, cmd, args, hash, expired())
	}

	result, err := cmd.Execute(ctx, c, args, p.Versions, p.ActionID)
	if err != nil {
		_ = g.Store.Finish(context.WithoutCancel(ctx), p.ActionID, Failed, nil, dur(g.ResultTTL, 24*time.Hour))
		ev.Name, ev.Reason = "failed", err.Error()
		g.audit(ctx, ev)
		// 412 системы (upstream: TARGET_CHANGED) — то же, что ErrTargetChanged.
		var ae *apierr.Error
		if errors.Is(err, ErrTargetChanged) || errors.As(err, &ae) && ae.Reason == apierr.ReasonTargetChanged {
			return nil, g.reprepare(ctx, c, cmd, args, hash, apierr.New(apierr.FailedPrecondition, apierr.ReasonTargetChanged,
				"Записи изменились с момента подготовки.").WithRetry(false, 0))
		}
		if ae != nil {
			return nil, ae
		}
		return nil, apierr.New(apierr.Internal, apierr.ReasonActionFailed, "Действие не выполнено.").WithRetry(false, 0).WithCause(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		raw = []byte("null")
	}
	_ = g.Store.Finish(context.WithoutCancel(ctx), p.ActionID, Done, raw, dur(g.ResultTTL, 24*time.Hour))
	ev.Name = "executed"
	g.audit(ctx, ev)
	return &Outcome{Status: "done", Body: map[string]any{"status": "done", "action_id": p.ActionID, "result": json.RawMessage(raw)}}, nil
}

// Check — режим допустим для окружения.
func (g *Gate) Check(production, allowInsecure bool) error {
	switch g.Mode {
	case Signed:
		if g.Verifier == nil {
			return errors.New("CONFIRMATION=signed: нужна проверка согласий (ISSUER_N_CONSENT=true или CONSENT_VERIFY)")
		}
		if g.Audience == "" {
			return errors.New("CONFIRMATION=signed: нужен SERVER_AUDIENCE")
		}
	case ChallengeMode:
		if production && !allowInsecure {
			return errors.New("CONFIRMATION=challenge в ENV=production: не защищает от prompt injection (ALLOW_INSECURE_CONFIRMATION=true, если осознанно)")
		}
	case Disabled:
	default:
		return fmt.Errorf("CONFIRMATION=%q: signed, challenge или disabled", g.Mode)
	}
	if g.Store == nil && g.Mode != Disabled {
		return errors.New("нет хранилища подтверждений (REDIS_URL)")
	}
	return nil
}
