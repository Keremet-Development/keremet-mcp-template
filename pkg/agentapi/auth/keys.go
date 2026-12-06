package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"
)

// Keys — открытые ключи издателя по kid.
type Keys interface {
	// Key — ключ по kid. errUnknownKID — такого нет (токен не принят); другая ошибка — ключи недоступны.
	Key(ctx context.Context, kid string) (crypto.PublicKey, error)
}

var errUnknownKID = errors.New("auth: неизвестный kid")

// StaticKeys — ключи из настроек (PEM). Ключ без kid подходит к любому kid.
type StaticKeys map[string]crypto.PublicKey

// Key реализует Keys.
func (s StaticKeys) Key(_ context.Context, kid string) (crypto.PublicKey, error) {
	if k, ok := s[kid]; ok {
		return k, nil
	}
	if k, ok := s[""]; ok {
		return k, nil
	}
	return nil, errUnknownKID
}

// ParsePEM — открытый ключ (PKIX "PUBLIC KEY", "RSA PUBLIC KEY" или сертификат).
func ParsePEM(data string) (crypto.PublicKey, error) {
	block, _ := pem.Decode([]byte(data))
	if block == nil {
		return nil, errors.New("auth: не PEM")
	}
	switch block.Type {
	case "PUBLIC KEY":
		return x509.ParsePKIXPublicKey(block.Bytes)
	case "RSA PUBLIC KEY":
		return x509.ParsePKCS1PublicKey(block.Bytes)
	case "CERTIFICATE":
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		return cert.PublicKey, nil
	}
	return nil, fmt.Errorf("auth: PEM %q — не открытый ключ", block.Type)
}

// JWKS — ключи по адресу издателя. Кэш 10 минут; незнакомый kid — перечитать, но не чаще раза в минуту.
// Если JWKS недоступен, работаем на прежних ключах.
type JWKS struct {
	URL  string
	HTTP *http.Client

	mu        sync.Mutex
	keys      map[string]crypto.PublicKey
	fetchedAt time.Time
	triedAt   time.Time
	now       func() time.Time
}

const (
	jwksTTL     = 10 * time.Minute
	jwksRefetch = time.Minute
)

// Key реализует Keys.
func (j *JWKS) Key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now
	if j.now != nil {
		now = j.now
	}
	fresh := now().Sub(j.fetchedAt) < jwksTTL
	if k, ok := j.keys[kid]; ok && fresh {
		return k, nil
	}
	if j.keys != nil && now().Sub(j.triedAt) < jwksRefetch {
		if k, ok := j.keys[kid]; ok {
			return k, nil
		}
		return nil, errUnknownKID
	}
	j.triedAt = now()
	keys, err := j.fetch(ctx)
	if err != nil {
		if k, ok := j.keys[kid]; ok {
			return k, nil
		}
		return nil, err
	}
	j.keys, j.fetchedAt = keys, now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errUnknownKID
}

func (j *JWKS) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	client := j.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: JWKS недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth: JWKS ответил %d", resp.StatusCode)
	}
	var set struct {
		Keys []JWK `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, fmt.Errorf("auth: JWKS: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range set.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if pub, err := k.PublicKey(); err == nil {
			keys[k.Kid] = pub
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("auth: в JWKS нет подходящих ключей")
	}
	return keys, nil
}

// JWK — открытый ключ в JWK (RFC 7517): RSA, EC (P-256/384/521), OKP Ed25519.
type JWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// PublicKey — ключ из JWK. Слабые RSA (< 2048 бит) отвергаются.
func (k JWK) PublicKey() (crypto.PublicKey, error) {
	b64 := base64.RawURLEncoding.DecodeString
	switch k.Kty {
	case "RSA":
		n, err1 := b64(k.N)
		e, err2 := b64(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("auth: испорченный RSA JWK")
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < 2048 {
			return nil, errors.New("auth: RSA короче 2048 бит")
		}
		return pub, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("auth: кривая %q не поддержана", k.Crv)
		}
		x, err1 := b64(k.X)
		y, err2 := b64(k.Y)
		if err1 != nil || err2 != nil {
			return nil, errors.New("auth: испорченный EC JWK")
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return nil, errors.New("auth: испорченный EC JWK")
		}
		// проверка точки на кривой — через разбор несжатой формы
		raw := append(append([]byte{4}, x...), y...)
		pub, err := ecdsa.ParseUncompressedPublicKey(curve, raw)
		if err != nil {
			return nil, fmt.Errorf("auth: EC JWK: %w", err)
		}
		return pub, nil
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("auth: OKP %q не поддержан", k.Crv)
		}
		x, err := b64(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("auth: испорченный Ed25519 JWK")
		}
		return ed25519.PublicKey(x), nil
	}
	return nil, fmt.Errorf("auth: kty %q не поддержан", k.Kty)
}
