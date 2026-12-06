package action

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisStore — хранилище в Redis: несколько экземпляров сервера видят одно и то же, Claim атомарен (Lua).
//
// Ключи: <prefix>act:<id> — действие (JSON как есть), <prefix>act:<id>:state — состояние,
// <prefix>act:<id>:result — результат, <prefix>jti:<jti> — использованное согласие. Тело в Lua не
// разбирается: cjson путает пустые массивы с объектами и округляет длинные числа.
type RedisStore struct {
	Client redis.UniversalClient
	// Prefix ключей; пусто — "agentapi:".
	Prefix string
}

func (r *RedisStore) keys(id string) (body, state, result string) {
	p := r.Prefix
	if p == "" {
		p = "agentapi:"
	}
	base := p + "act:" + id
	return base, base + ":state", base + ":result"
}

// Save реализует Store.
func (r *RedisStore) Save(ctx context.Context, p *PendingAction, ttl time.Duration) error {
	cp := clone(p)
	cp.State, cp.Result = "", nil
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	body, state, _ := r.keys(p.ActionID)
	_, err = r.Client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.Set(ctx, body, b, ttl)
		tx.Set(ctx, state, string(Pending), ttl)
		return nil
	})
	return err
}

// Get реализует Store.
func (r *RedisStore) Get(ctx context.Context, id string) (*PendingAction, error) {
	body, state, result := r.keys(id)
	vals, err := r.Client.MGet(ctx, body, state, result).Result()
	if err != nil {
		return nil, err
	}
	b, ok := vals[0].(string)
	if !ok {
		return nil, nil
	}
	var p PendingAction
	if err := json.Unmarshal([]byte(b), &p); err != nil {
		return nil, err
	}
	if s, ok := vals[1].(string); ok {
		p.State = State(s)
	} else {
		return nil, nil
	}
	if res, ok := vals[2].(string); ok {
		p.Result = json.RawMessage(res)
	}
	return &p, nil
}

// claimScript: pending → executing, срок ключа сохраняется.
var claimScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= 'pending' then return 0 end
redis.call('SET', KEYS[1], 'executing', 'KEEPTTL')
return 1
`)

// Claim реализует Store.
func (r *RedisStore) Claim(ctx context.Context, id string) (bool, error) {
	_, state, _ := r.keys(id)
	n, err := claimScript.Run(ctx, r.Client, []string{state}).Int()
	return n == 1, err
}

// Finish реализует Store.
func (r *RedisStore) Finish(ctx context.Context, id string, st State, result json.RawMessage, ttl time.Duration) error {
	body, state, res := r.keys(id)
	_, err := r.Client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.Set(ctx, state, string(st), ttl)
		if len(result) > 0 {
			tx.Set(ctx, res, []byte(result), ttl)
		}
		tx.PExpire(ctx, body, ttl)
		return nil
	})
	return err
}

// UseOnce реализует Store: SET NX до срока согласия.
func (r *RedisStore) UseOnce(ctx context.Context, jti string, until time.Time) (bool, error) {
	ttl := time.Until(until)
	if ttl < time.Second {
		ttl = time.Second
	}
	p := r.Prefix
	if p == "" {
		p = "agentapi:"
	}
	return r.Client.SetNX(ctx, p+"jti:"+jti, 1, ttl).Result()
}

