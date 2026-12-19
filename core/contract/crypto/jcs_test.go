package crypto

import (
	"bytes"
	"crypto/ed25519"
	"testing"
)

func TestCanonicalizeRFCSample(t *testing.T) {
	// RFC 8785 Appendix B 的双精度数字样例。
	input := []byte(`{"numbers":[333333333.33333329,1E30,4.50,2e-3,1e-27]}`)
	want := []byte(`{"numbers":[333333333.3333333,1e+30,4.5,0.002,1e-27]}`)
	got, err := Canonicalize(input)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("JCS output = %s, want %s", got, want)
	}
}

func TestCanonicalizeRejectsDuplicateAndTrailingData(t *testing.T) {
	for _, input := range []string{`{"a":1,"a":2}`, `{"a":1} {"b":2}`, `{"a":1}x`} {
		if _, err := Canonicalize([]byte(input)); err == nil {
			t.Fatalf("Canonicalize(%q) accepted invalid input", input)
		}
	}
}

func TestSignVerifyCanonicalJSON(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for index := range seed {
		seed[index] = byte(index)
	}
	private := ed25519.NewKeyFromSeed(seed)
	signature, err := Sign(private, []byte(`{"b":2,"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(private.Public().(ed25519.PublicKey), []byte(` { "a" : 1, "b": 2 } `), signature); err != nil {
		t.Fatal(err)
	}
	if err := Verify(private.Public().(ed25519.PublicKey), []byte(`{"a":1,"b":3}`), signature); err == nil {
		t.Fatal("changed JSON accepted")
	}
}
