package secret_test

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"

	"github.com/wqfc09/unimi/core/contract/roles/secret"
)

type signer struct{ key ed25519.PrivateKey }

func (s signer) Sign(b []byte) []byte { return ed25519.Sign(s.key, b) }

func TestEnvelopeSealOpenAndTamper(t *testing.T) {
	_, signing, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	env, err := secret.Seal(recipient.PublicKey().Bytes(), []byte("token"), []byte("request-nonce"), signer{signing}, "ed25519:"+base64.StdEncoding.EncodeToString(signing.Public().(ed25519.PublicKey)))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := secret.Open(env, recipient, []byte("request-nonce"), signing.Public().(ed25519.PublicKey))
	if err != nil || string(plain) != "token" {
		t.Fatalf("open=%q err=%v", plain, err)
	}
	env.Ciphertext += "A"
	if _, err := secret.Open(env, recipient, []byte("request-nonce"), signing.Public().(ed25519.PublicKey)); err == nil {
		t.Fatal("tampered envelope accepted")
	}
}
