package record

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"fmt"

	"github.com/nmeilick/wisp/api"
)

// Sealed secret lines are HPKE (RFC 9180) single-shot messages: DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, and
// ChaCha20-Poly1305, with sealInfo as the info string. A sealed message is the encapsulated key followed by the
// ciphertext.
const sealInfo = "wisp recording secret v1"

func sealSuite() (hpke.KDF, hpke.AEAD) { return hpke.HKDFSHA256(), hpke.ChaCha20Poly1305() }

// NewSealKeys generates a seal key pair and returns the public and the private key in their text forms
// (api.SealKeyPrefix and api.SealPrivatePrefix).
func NewSealKeys() (public, private string, err error) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	enc := base64.RawURLEncoding
	return api.SealKeyPrefix + enc.EncodeToString(k.PublicKey().Bytes()), api.SealPrivatePrefix + enc.EncodeToString(k.Bytes()), nil
}

// SealPublicKey returns the public key of a private seal key, both in their text forms.
func SealPublicKey(private string) (string, error) {
	b, err := api.ParseSealPrivateKey(private)
	if err != nil {
		return "", err
	}
	k, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return "", err
	}
	return api.SealKeyPrefix + base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// sealer encrypts secret lines to an auditor's public key.
type sealer struct{ pk hpke.PublicKey }

func newSealer(public string) (*sealer, error) {
	b, err := api.ParseSealKey(public)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(b)
	if err != nil {
		return nil, fmt.Errorf("seal key: %w", err)
	}
	s := &sealer{pk: pk}
	if _, err := s.seal(nil); err != nil {
		// A low-order point (all zeros, say) parses but seals nothing.
		return nil, fmt.Errorf("seal key: %w", err)
	}
	return s, nil
}

func (s *sealer) seal(plain []byte) ([]byte, error) {
	kdf, aead := sealSuite()
	return hpke.Seal(s.pk, kdf, aead, []byte(sealInfo), plain)
}

// Unsealer opens sealed secret lines with the auditor's private key.
type Unsealer struct{ k hpke.PrivateKey }

// NewUnsealer reads a private seal key in its text form.
func NewUnsealer(private string) (*Unsealer, error) {
	b, err := api.ParseSealPrivateKey(private)
	if err != nil {
		return nil, err
	}
	k, err := hpke.DHKEM(ecdh.X25519()).NewPrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("seal key: %w", err)
	}
	return &Unsealer{k: k}, nil
}

// Open decrypts a sealed line.
func (u *Unsealer) Open(sealed []byte) ([]byte, error) {
	kdf, aead := sealSuite()
	b, err := hpke.Open(u.k, kdf, aead, []byte(sealInfo), sealed)
	if err != nil {
		return nil, fmt.Errorf("record: a sealed line does not open with this key: %w", err)
	}
	return b, nil
}
