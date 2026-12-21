// Package auth handles bounded API-key hashing and trusted request principals.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	MemoryKiB     = 32 * 1024
	Iterations    = 3
	Lanes         = 1
	MaxKeys       = 1000
	KeyLength     = 59
	phcParameters = "$argon2id$v=19$m=32768,t=3,p=1$"
)

var (
	ErrBusy        = errors.New("key verification capacity is busy")
	ErrInvalid     = errors.New("invalid credentials")
	ErrUnavailable = errors.New("authentication is unavailable")
	hashSlots      = make(chan struct{}, 2)
)

type GeneratedKey struct {
	Prefix string
	Value  string
	Hash   []byte `json:"-"`
}

func takeSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case hashSlots <- struct{}{}:
		return func() { <-hashSlots }, nil
	default:
		return nil, ErrBusy
	}
}

// Generate returns the value once; only Prefix and Hash belong in storage.
func Generate(ctx context.Context) (GeneratedKey, error) {
	release, err := takeSlot(ctx)
	if err != nil {
		return GeneratedKey{}, err
	}
	defer release()
	var prefixBytes [9]byte
	var secret [32]byte
	var salt [16]byte
	defer clear(secret[:])
	defer clear(salt[:])
	for _, b := range [][]byte{prefixBytes[:], secret[:], salt[:]} {
		if _, err := rand.Read(b); err != nil {
			return GeneratedKey{}, ErrUnavailable
		}
	}
	prefix := "er_" + base64.RawURLEncoding.EncodeToString(prefixBytes[:])
	value := prefix + "." + base64.RawURLEncoding.EncodeToString(secret[:])
	raw := []byte(value)
	defer clear(raw)
	digest := argon2.IDKey(raw, salt[:], Iterations, MemoryKiB, Lanes, 32)
	defer clear(digest)
	if err := ctx.Err(); err != nil {
		return GeneratedKey{}, err
	}
	encoded := phcParameters + base64.RawStdEncoding.EncodeToString(salt[:]) + "$" + base64.RawStdEncoding.EncodeToString(digest)
	return GeneratedKey{Prefix: prefix, Value: value, Hash: []byte(encoded)}, nil
}

// Prefix parses exactly the generated namespace, including canonical base64.
func Prefix(value string) (string, bool) {
	if len(value) != KeyLength || !strings.HasPrefix(value, "er_") || value[15] != '.' {
		return "", false
	}
	p, err := base64.RawURLEncoding.Strict().DecodeString(value[3:15])
	if err != nil || len(p) != 9 {
		return "", false
	}
	s, err := base64.RawURLEncoding.Strict().DecodeString(value[16:])
	if err != nil || len(s) != 32 {
		return "", false
	}
	clear(s)
	return value[:15], true
}

// Verify accepts only the fixed PHC parameters, before allocating Argon2 memory.
func Verify(ctx context.Context, value string, stored []byte) (bool, error) {
	if _, ok := Prefix(value); !ok || len(stored) > 128 || !strings.HasPrefix(string(stored), phcParameters) {
		return false, ErrInvalid
	}
	parts := strings.Split(strings.TrimPrefix(string(stored), phcParameters), "$")
	if len(parts) != 2 {
		return false, ErrInvalid
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[0])
	if err != nil || len(salt) != 16 {
		return false, ErrInvalid
	}
	defer clear(salt)
	expected, err := base64.RawStdEncoding.Strict().DecodeString(parts[1])
	if err != nil || len(expected) != 32 {
		return false, ErrInvalid
	}
	defer clear(expected)
	release, err := takeSlot(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	raw := []byte(value)
	defer clear(raw)
	digest := argon2.IDKey(raw, salt, Iterations, MemoryKiB, Lanes, 32)
	defer clear(digest)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(digest, expected) == 1, nil
}
