package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	contractcrypto "github.com/wqfc09/unimi/core/contract/crypto"
)

const (
	EnvelopeVersion  = "secret-envelope.v1"
	EnvelopeAEAD     = "AES-256-GCM"
	maxEnvelopeBytes = 2 << 20
)

// Envelope is the application-encrypted secret response. The recipient key is
// X25519; the node identity signature remains Ed25519 and is never reused for
// encryption. The signature covers every field except Signature.
type Envelope struct {
	Version    string `json:"version"`
	Algorithm  string `json:"algorithm"`
	Recipient  string `json:"recipient"`
	Ephemeral  string `json:"ephemeral"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
	Signer     string `json:"signer"`
	Signature  string `json:"signature"`
}

// RequestAuth binds a secret request to one nonce and its Ed25519 node identity.
type RequestAuth struct {
	Version   string `json:"version"`
	Node      string `json:"node"`
	Principal string `json:"principal"`
	Ref       string `json:"ref"`
	Nonce     string `json:"nonce"`
	Signer    string `json:"signer"`
	Signature string `json:"signature"`
}

func newNonce(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("random nonce: %w", err)
	}
	return b, nil
}

// Seal encrypts plaintext to recipientPublic and signs the envelope metadata.
func Seal(recipientPublic []byte, plaintext, aad []byte, signer contractcrypto.Signer, signerPublic string) (Envelope, error) {
	if len(recipientPublic) != 32 || signer == nil || !strings.HasPrefix(signerPublic, "ed25519:") {
		return Envelope{}, errors.New("secret envelope recipient and signer are required")
	}
	recipient, err := ecdh.X25519().NewPublicKey(recipientPublic)
	if err != nil {
		return Envelope{}, fmt.Errorf("recipient key: %w", err)
	}
	ephemeral, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Envelope{}, fmt.Errorf("ephemeral key: %w", err)
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return Envelope{}, fmt.Errorf("key agreement: %w", err)
	}
	block, err := aes.NewCipher(shared)
	if err != nil {
		return Envelope{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return Envelope{}, err
	}
	nonce, err := newNonce(aead.NonceSize())
	if err != nil {
		return Envelope{}, err
	}
	ciphertext := aead.Seal(nil, nonce, plaintext, aad)
	env := Envelope{Version: EnvelopeVersion, Algorithm: EnvelopeAEAD, Recipient: encode(recipientPublic), Ephemeral: encode(ephemeral.PublicKey().Bytes()), Nonce: encode(nonce), Ciphertext: encode(ciphertext), Signer: signerPublic}
	sig, err := contractcrypto.SignWithSigner(signer, unsignedJSON(env))
	if err != nil {
		return Envelope{}, err
	}
	env.Signature = encode(sig)
	return env, env.Validate()
}

// Open decrypts and validates an envelope with the recipient's X25519 private key.
func Open(env Envelope, recipient *ecdh.PrivateKey, aad []byte, signerPublic ed25519.PublicKey) ([]byte, error) {
	if err := env.Validate(); err != nil {
		return nil, err
	}
	if recipient == nil || len(signerPublic) != ed25519.PublicKeySize {
		return nil, errors.New("recipient and signer key are required")
	}
	sig, err := decode(env.Signature)
	if err != nil {
		return nil, err
	}
	if err = contractcrypto.Verify(signerPublic, unsignedJSON(env), sig); err != nil {
		return nil, fmt.Errorf("envelope signature: %w", err)
	}
	ephemeralBytes, _ := decode(env.Ephemeral)
	ephemeral, err := ecdh.X25519().NewPublicKey(ephemeralBytes)
	if err != nil {
		return nil, err
	}
	shared, err := recipient.ECDH(ephemeral)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(shared)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce, _ := decode(env.Nonce)
	ciphertext, _ := decode(env.Ciphertext)
	return aead.Open(nil, nonce, ciphertext, aad)
}

func (e Envelope) Validate() error {
	if e.Version != EnvelopeVersion || e.Algorithm != EnvelopeAEAD || e.Signer == "" {
		return errors.New("secret envelope header invalid")
	}
	for name, value := range map[string]string{"recipient": e.Recipient, "ephemeral": e.Ephemeral, "nonce": e.Nonce, "ciphertext": e.Ciphertext, "signature": e.Signature} {
		if value == "" {
			return fmt.Errorf("secret envelope %s missing", name)
		}
		if _, err := decode(value); err != nil {
			return fmt.Errorf("secret envelope %s invalid: %w", name, err)
		}
	}
	data, err := json.Marshal(e)
	if err != nil || len(data) > maxEnvelopeBytes {
		return errors.New("secret envelope too large")
	}
	return nil
}

func unsignedJSON(e Envelope) []byte  { e.Signature = ""; b, _ := json.Marshal(e); return b }
func encode(b []byte) string          { return base64.RawStdEncoding.EncodeToString(b) }
func decode(s string) ([]byte, error) { return base64.RawStdEncoding.Strict().DecodeString(s) }
