package nodekey

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"time"
)

// tlsSigner 适配标准库签名接口；节点私钥仍留在 nodekey 包内。
type tlsSigner struct{ key *Key }

func (s tlsSigner) Public() crypto.PublicKey { return s.key.private.Public() }
func (s tlsSigner) Sign(_ io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts.HashFunc() != crypto.Hash(0) {
		return nil, errors.New("节点 TLS 签名仅支持 Ed25519 原始消息")
	}
	if options, ok := opts.(*ed25519.Options); ok && options.Context != "" {
		return nil, errors.New("节点 TLS 签名不支持 Ed25519 上下文")
	}
	return s.key.Sign(message), nil
}

// TLSCertificate 生成短期自签证书；对端必须钉住节点公钥，不使用公共 CA 信任。
func (k *Key) TLSCertificate() (tls.Certificate, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Unimi node"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	signer := tlsSigner{key: k}
	der, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: signer, Leaf: leaf}, nil
}
