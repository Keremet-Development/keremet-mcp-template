package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"strings"
	"time"

	"git.infocom.lan/kyzmat-ai/mcp-template/pkg/agentapi/caller"
)

// ClientAuth — ось «Клиент»: какая платформа прислала запрос (по ключу).
type ClientAuth interface {
	// Identify — клиент по ключу. nil без ошибки — ключ не подошёл. Ошибка — хранилище недоступно (500).
	Identify(ctx context.Context, key string) (*caller.Client, error)
	// Required — без ключа нельзя.
	Required() bool
}

// NoClient — ключ клиента не проверяется (сервер закрыт сетью).
type NoClient struct{}

func (NoClient) Identify(context.Context, string) (*caller.Client, error) { return nil, nil }
func (NoClient) Required() bool                                           { return false }

// ClientKey — ключ и кто это.
type ClientKey struct {
	ID, Name, Key string
}

// ClientKeys — один или несколько ключей из настроек (PLATFORM_KEY; PLATFORM_0_KEY…). Ротация: новый ключ
// рядом со старым, потом старый убрать.
type ClientKeys []ClientKey

// Identify реализует ClientAuth. Сравнение — за постоянное время, по всем ключам.
func (ks ClientKeys) Identify(_ context.Context, key string) (*caller.Client, error) {
	if key == "" {
		return nil, nil
	}
	var found *caller.Client
	for _, k := range ks {
		if k.Key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(k.Key)) == 1 {
			found = &caller.Client{ID: k.ID, Name: k.Name}
		}
	}
	return found, nil
}
func (ClientKeys) Required() bool { return true }

// Optional — ключ клиента необязателен: опознаётся, если пришёл (платформа без человека — по нему),
// но запросы без него тоже принимаются (AUTH_MODE=user_token без REQUIRE_PLATFORM_KEY).
type Optional struct{ ClientAuth }

func (Optional) Required() bool { return false }

// StoredKey — запись хранилища: только хэш ключа.
type StoredKey struct {
	ID, Name  string
	Hash      [32]byte // sha256 ключа целиком
	ExpiresAt time.Time
	RevokedAt time.Time
}

// KeyStore — база или файл ключей: выдача и отзыв без перезапуска.
type KeyStore interface {
	// Lookup — запись по id; nil — нет.
	Lookup(ctx context.Context, id string) (*StoredKey, error)
}

// StoreKeys — ключи вида kpk_<id>_<секрет> из хранилища.
type StoreKeys struct {
	Store KeyStore
	Now   func() time.Time
}

// KeyPrefix — начало ключа из хранилища.
const KeyPrefix = "kpk_"

// Identify реализует ClientAuth.
func (s StoreKeys) Identify(ctx context.Context, key string) (*caller.Client, error) {
	rest, ok := strings.CutPrefix(key, KeyPrefix)
	if !ok {
		return nil, nil
	}
	id, secret, ok := strings.Cut(rest, "_")
	if !ok || id == "" || secret == "" {
		return nil, nil
	}
	rec, err := s.Store.Lookup(ctx, id)
	if err != nil || rec == nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(key))
	if subtle.ConstantTimeCompare(sum[:], rec.Hash[:]) != 1 {
		return nil, nil
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	if !rec.RevokedAt.IsZero() && !now.Before(rec.RevokedAt) || !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		return nil, nil
	}
	return &caller.Client{ID: rec.ID, Name: rec.Name}, nil
}
func (StoreKeys) Required() bool { return true }
