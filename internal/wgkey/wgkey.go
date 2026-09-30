// Package wgkey implements Curve25519 keys in the formats used by WireGuard
// and AmneziaWG: base64 for configuration files and hex for the UAPI.
package wgkey

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/curve25519"
)

// Len is the length of a key in bytes.
const Len = 32

// Key is a Curve25519 private or public key.
type Key [Len]byte

// NewPrivate generates a new clamped private key.
func NewPrivate() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return Key{}, err
	}
	k.clamp()
	return k, nil
}

// MustNewPrivate is like NewPrivate but panics on failure of the system RNG.
func MustNewPrivate() Key {
	k, err := NewPrivate()
	if err != nil {
		panic(err)
	}
	return k
}

func (k *Key) clamp() {
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
}

// Public derives the public key from a private key.
func (k Key) Public() Key {
	var pub Key
	out, err := curve25519.X25519(k[:], curve25519.Basepoint)
	if err != nil {
		// Only possible for low-order points, which a clamped private key never produces.
		panic(err)
	}
	copy(pub[:], out)
	return pub
}

// IsZero reports whether the key is all zeroes.
func (k Key) IsZero() bool { return k == Key{} }

// String returns the standard base64 form used in WireGuard configs.
func (k Key) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

// URLString returns unpadded URL-safe base64, convenient for links.
func (k Key) URLString() string { return base64.RawURLEncoding.EncodeToString(k[:]) }

// Hex returns the lowercase hex form used by the WireGuard UAPI.
func (k Key) Hex() string { return hex.EncodeToString(k[:]) }

// Short returns an abbreviated form for logs and UI.
func (k Key) Short() string { return k.String()[:8] }

// Parse accepts standard base64, URL-safe base64 (padded or not) or hex.
func Parse(s string) (Key, error) {
	s = strings.TrimSpace(s)
	var k Key
	var b []byte
	var err error
	switch {
	case len(s) == 64:
		b, err = hex.DecodeString(s)
	case strings.ContainsAny(s, "-_"):
		b, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	default:
		b, err = base64.StdEncoding.DecodeString(s)
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(s)
		}
	}
	if err != nil {
		return Key{}, fmt.Errorf("invalid key: %w", err)
	}
	if len(b) != Len {
		return Key{}, errors.New("invalid key: wrong length")
	}
	copy(k[:], b)
	return k, nil
}

// MarshalText implements encoding.TextMarshaler.
func (k Key) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (k *Key) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*k = Key{}
		return nil
	}
	parsed, err := Parse(string(b))
	if err != nil {
		return err
	}
	*k = parsed
	return nil
}
