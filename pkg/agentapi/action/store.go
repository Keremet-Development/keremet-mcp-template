package action

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// State — состояние ожидающего действия.
type State string

const (
	Pending   State = "pending"
	Executing State = "executing"
	Done      State = "done"
	Failed    State = "failed"
)

// PendingAction — подготовленное действие (actions.md, раздел 3).
type PendingAction struct {
	ActionID     string            `json:"action_id"`
	Tool         string            `json:"tool"`
	ArgsHash     string            `json:"args_hash"`
	Subject      string            `json:"subject"`
	ClientID     string            `json:"client_id,omitempty"`
	Challenge    string            `json:"challenge"`
	Versions     map[string]string `json:"versions,omitempty"`
	Summary      string            `json:"summary"`
	Changes      []Change          `json:"changes,omitempty"`
	Affected     int               `json:"affected"`
	Irreversible bool              `json:"irreversible"`
	ExpiresAt    time.Time         `json:"expires_at"`
	State        State             `json:"state"`
	Result       json.RawMessage   `json:"result,omitempty"`
}

// Store — где живут ожидающие действия и использованные согласия. Реализации: память (один экземпляр
// сервера, тесты) и Redis (несколько экземпляров).
type Store interface {
	// Save — новое действие; ttl — сколько хранить.
	Save(ctx context.Context, p *PendingAction, ttl time.Duration) error
	// Get — действие по id; nil — нет (истекло или не было).
	Get(ctx context.Context, actionID string) (*PendingAction, error)
	// Claim атомарно переводит pending → executing. ok=false — состояние было другим (его и вернёт Get).
	Claim(ctx context.Context, actionID string) (ok bool, err error)
	// Finish — executing → done/failed с результатом; ttl — сколько хранить результат.
	Finish(ctx context.Context, actionID string, state State, result json.RawMessage, ttl time.Duration) error
	// UseOnce отмечает jti согласия до until. false — уже был.
	UseOnce(ctx context.Context, jti string, until time.Time) (bool, error)
}

// MemoryStore — хранилище в памяти процесса.
type MemoryStore struct {
	mu   sync.Mutex
	acts map[string]memEntry
	jtis map[string]time.Time
	Now  func() time.Time
}

type memEntry struct {
	p       PendingAction
	expires time.Time
}

// NewMemoryStore — пустое хранилище.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{acts: map[string]memEntry{}, jtis: map[string]time.Time{}}
}

func (m *MemoryStore) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *MemoryStore) sweep() {
	now := m.now()
	for k, e := range m.acts {
		if !now.Before(e.expires) {
			delete(m.acts, k)
		}
	}
	for k, t := range m.jtis {
		if !now.Before(t) {
			delete(m.jtis, k)
		}
	}
}

// Save реализует Store.
func (m *MemoryStore) Save(_ context.Context, p *PendingAction, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	m.acts[p.ActionID] = memEntry{p: clone(p), expires: m.now().Add(ttl)}
	return nil
}

// Get реализует Store.
func (m *MemoryStore) Get(_ context.Context, id string) (*PendingAction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.acts[id]
	if !ok || !m.now().Before(e.expires) {
		return nil, nil
	}
	p := clone(&e.p)
	return &p, nil
}

// Claim реализует Store.
func (m *MemoryStore) Claim(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.acts[id]
	if !ok || !m.now().Before(e.expires) || e.p.State != Pending {
		return false, nil
	}
	e.p.State = Executing
	m.acts[id] = e
	return true, nil
}

// Finish реализует Store.
func (m *MemoryStore) Finish(_ context.Context, id string, state State, result json.RawMessage, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.acts[id]
	if !ok {
		return nil
	}
	e.p.State, e.p.Result, e.expires = state, result, m.now().Add(ttl)
	m.acts[id] = e
	return nil
}

// UseOnce реализует Store.
func (m *MemoryStore) UseOnce(_ context.Context, jti string, until time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweep()
	if _, seen := m.jtis[jti]; seen {
		return false, nil
	}
	m.jtis[jti] = until
	return true, nil
}

func clone(p *PendingAction) PendingAction {
	b, _ := json.Marshal(p)
	var out PendingAction
	_ = json.Unmarshal(b, &out)
	return out
}
