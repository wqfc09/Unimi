package crypto

import (
	"crypto/ed25519"
	"errors"
	"fmt"
)

// Signer 是节点密钥等受保护签名实现的最小适配接口。
// 输入必须是已 canonicalize 的 JSON 字节；实现不得把私钥暴露给契约层。
type Signer interface {
	Sign([]byte) []byte
}

// SignCanonical 使用 Ed25519 对已经 canonicalize 的 JSON 字节签名。
func SignCanonical(private ed25519.PrivateKey, canonical []byte) ([]byte, error) {
	if len(private) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid Ed25519 private key")
	}
	return ed25519.Sign(private, canonical), nil
}

// VerifyCanonical 校验已经 canonicalize 的 JSON 字节上的 Ed25519 签名。
func VerifyCanonical(public ed25519.PublicKey, canonical, signature []byte) error {
	if len(public) != ed25519.PublicKeySize {
		return errors.New("invalid Ed25519 public key")
	}
	if len(signature) != ed25519.SignatureSize {
		return errors.New("invalid Ed25519 signature")
	}
	if !ed25519.Verify(public, canonical, signature) {
		return errors.New("invalid Ed25519 signature")
	}
	return nil
}

// Sign 将 JSON canonicalize 后使用 Ed25519 签名。
func Sign(private ed25519.PrivateKey, jsonData []byte) ([]byte, error) {
	canonical, err := Canonicalize(jsonData)
	if err != nil {
		return nil, fmt.Errorf("canonicalize JSON for signing: %w", err)
	}
	return SignCanonical(private, canonical)
}

// SignWithSigner 将 JSON canonicalize 后交给受保护的签名实现。
func SignWithSigner(signer Signer, jsonData []byte) ([]byte, error) {
	if signer == nil {
		return nil, errors.New("signer is required")
	}
	canonical, err := Canonicalize(jsonData)
	if err != nil {
		return nil, fmt.Errorf("canonicalize JSON for signing: %w", err)
	}
	signature := signer.Sign(canonical)
	if len(signature) != ed25519.SignatureSize {
		return nil, errors.New("signer returned an invalid Ed25519 signature")
	}
	return signature, nil
}

// Verify 将 JSON canonicalize 后校验 Ed25519 签名。
func Verify(public ed25519.PublicKey, jsonData, signature []byte) error {
	canonical, err := Canonicalize(jsonData)
	if err != nil {
		return fmt.Errorf("canonicalize JSON for verification: %w", err)
	}
	return VerifyCanonical(public, canonical, signature)
}

// SignJSON 是 Sign 的语义别名，便于调用点明确输入尚未 canonicalize。
func SignJSON(private ed25519.PrivateKey, jsonData []byte) ([]byte, error) {
	return Sign(private, jsonData)
}

// VerifyJSON 是 Verify 的语义别名，便于调用点明确输入尚未 canonicalize。
func VerifyJSON(public ed25519.PublicKey, jsonData, signature []byte) error {
	return Verify(public, jsonData, signature)
}
