// Package nodekey 保存本机节点身份；文件丢失时由调用方决定是否允许首次创建。
package nodekey

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
)

// Key 仅提供签名与公钥；私钥始终留在包内。
type Key struct {
	private ed25519.PrivateKey
}

// Public 返回节点记录使用的公钥格式。
func (k *Key) Public() string {
	return "ed25519:" + base64.StdEncoding.EncodeToString(k.private.Public().(ed25519.PublicKey))
}

// Sign 对调用方提供的原始字节签名；消息编码由对应协议负责。
func (k *Key) Sign(data []byte) []byte { return ed25519.Sign(k.private, data) }

// Format 使日志格式化只呈现公钥。
func (k Key) Format(state fmt.State, _ rune) { _, _ = fmt.Fprint(state, k.Public()) }

// MarshalJSON 阻止将整个密钥对象误作数据传输对象。
func (*Key) MarshalJSON() ([]byte, error) {
	return nil, errs.New(errs.InvalidInput, "node_key_not_serializable", "节点密钥不能序列化，请使用公钥")
}

// Verify 校验公钥格式和签名；无效输入不会进入底层验签。
func Verify(public string, data, signature []byte) error {
	encoded, ok := strings.CutPrefix(public, "ed25519:")
	if !ok {
		return errs.New(errs.InvalidInput, "node_public_key_invalid", "节点公钥格式无效")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(decoded) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(decoded) != encoded {
		return errs.New(errs.InvalidInput, "node_public_key_invalid", "节点公钥格式无效")
	}
	if !ed25519.Verify(ed25519.PublicKey(decoded), data, signature) {
		return errs.New(errs.PermissionDenied, "node_signature_invalid", "节点签名无效")
	}
	return nil
}

// LoadOrCreate 加载现有身份，或在明确允许时原子创建；不会覆盖已有文件。
// 已有节点记录时调用方必须传 allowCreate=false，防止丢失文件后自动更换身份。
func LoadOrCreate(path string, allowCreate bool) (*Key, error) {
	if path == "" {
		return nil, errs.New(errs.InvalidInput, "node_key_path_required", "需要节点密钥路径")
	}
	dir := filepath.Dir(path)
	if allowCreate {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, errs.Wrap(err, errs.Unavailable, "node_key_directory_failed", "无法创建节点密钥目录")
		}
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && !allowCreate {
		return nil, missingKey()
	}
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_directory_failed", "无法检查节点密钥目录")
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errs.New(errs.Precondition, "node_key_directory_unsafe", "节点密钥父目录须为私有目录（0700）")
	}
	key, err := load(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	if !allowCreate {
		return nil, missingKey()
	}
	return create(path)
}

func missingKey() error {
	return errs.New(errs.Precondition, "node_key_missing", "已有节点身份的密钥缺失，需要恢复原密钥")
}

func load(path string) (*Key, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_read_failed", "无法检查节点密钥文件")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errs.New(errs.Precondition, "node_key_file_unsafe", "节点密钥须为私有普通文件（0600）")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_read_failed", "无法读取节点密钥文件")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil, errs.New(errs.Precondition, "node_key_format_invalid", "节点密钥须为单个 PKCS8 PEM 私钥")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errs.Wrap(err, errs.Precondition, "node_key_format_invalid", "节点私钥格式无效")
	}
	private, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errs.New(errs.Precondition, "node_key_algorithm_invalid", "节点密钥须使用 Ed25519")
	}
	return &Key{private: private}, nil
}

func create(path string) (_ *Key, resultErr error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_generate_failed", "无法生成节点密钥")
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, errs.Wrap(err, errs.Internal, "node_key_encode_failed", "无法编码节点密钥")
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".node-key-*")
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_write_failed", "无法创建节点密钥临时文件")
	}
	defer func() {
		if err := os.Remove(temp.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errs.Wrap(errors.Join(resultErr, err), errs.Unavailable, "node_key_cleanup_failed", "无法清理节点密钥临时文件")
		}
	}()
	if _, err = temp.Write(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_write_failed", "无法写入或持久化节点密钥")
	}
	// 同目录硬链接原子占位；竞争者读取胜出的文件，始终不替换已有身份。
	if err := os.Link(temp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_create_failed", "无法原子创建节点密钥文件")
	}
	if err := os.Remove(temp.Name()); err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_cleanup_failed", "无法清理节点密钥临时文件")
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_key_sync_failed", "无法打开节点密钥目录进行持久化")
	}
	syncErr := directory.Sync()
	closeErr = directory.Close()
	if syncErr != nil || closeErr != nil {
		return nil, errs.Wrap(errors.Join(syncErr, closeErr), errs.Unavailable, "node_key_sync_failed", "无法持久化节点密钥目录，须保留现有文件后重试")
	}
	return load(path)
}

// EncryptionKey is the node's separate X25519 key used only for
// application-layer secret envelopes. It is deliberately stored separately
// from the Ed25519 identity key and never participates in node signatures.
type EncryptionKey struct {
	private *ecdh.PrivateKey
}

// Public returns the stable X25519 recipient key in transport-safe form.
func (k *EncryptionKey) Public() string {
	if k == nil || k.private == nil {
		return ""
	}
	return "x25519:" + base64.StdEncoding.EncodeToString(k.private.PublicKey().Bytes())
}

// PublicBytes returns a copy of the X25519 public key bytes.
func (k *EncryptionKey) PublicBytes() []byte {
	if k == nil || k.private == nil {
		return nil
	}
	return append([]byte(nil), k.private.PublicKey().Bytes()...)
}

// PrivateKey returns a fresh private-key object for the envelope decryptor.
// Callers must not persist the returned bytes or expose them in logs.
func (k *EncryptionKey) PrivateKey() (*ecdh.PrivateKey, error) {
	if k == nil || k.private == nil {
		return nil, errors.New("node encryption key unavailable")
	}
	return ecdh.X25519().NewPrivateKey(k.private.Bytes())
}

// LoadOrCreateEncryption loads a separate X25519 key, or atomically creates it
// when explicitly allowed. It never replaces an existing key and does not
// change the Ed25519 identity file.
func LoadOrCreateEncryption(path string, allowCreate bool) (*EncryptionKey, error) {
	if path == "" {
		return nil, errs.New(errs.InvalidInput, "node_encryption_key_path_required", "需要节点加密密钥路径")
	}
	dir := filepath.Dir(path)
	if allowCreate {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_directory_failed", "无法创建节点加密密钥目录")
		}
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && !allowCreate {
		return nil, missingEncryptionKey()
	}
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_directory_failed", "无法检查节点加密密钥目录")
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errs.New(errs.Precondition, "node_encryption_key_directory_unsafe", "节点加密密钥父目录须为私有目录（0700）")
	}
	key, err := loadEncryption(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	if !allowCreate {
		return nil, missingEncryptionKey()
	}
	return createEncryption(path)
}

func missingEncryptionKey() error {
	return errs.New(errs.Precondition, "node_encryption_key_missing", "节点加密密钥缺失，需要恢复原密钥")
}

func loadEncryption(path string) (*EncryptionKey, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_read_failed", "无法检查节点加密密钥文件")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errs.New(errs.Precondition, "node_encryption_key_file_unsafe", "节点加密密钥须为私有普通文件（0600）")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_read_failed", "无法读取节点加密密钥文件")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil, errs.New(errs.Precondition, "node_encryption_key_format_invalid", "节点加密密钥须为单个 PKCS8 PEM 私钥")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errs.Wrap(err, errs.Precondition, "node_encryption_key_format_invalid", "节点加密私钥格式无效")
	}
	private, ok := parsed.(*ecdh.PrivateKey)
	if !ok || private.Curve() != ecdh.X25519() {
		return nil, errs.New(errs.Precondition, "node_encryption_key_algorithm_invalid", "节点加密密钥须使用 X25519")
	}
	return &EncryptionKey{private: private}, nil
}

func createEncryption(path string) (_ *EncryptionKey, resultErr error) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_generate_failed", "无法生成节点加密密钥")
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, errs.Wrap(err, errs.Internal, "node_encryption_key_encode_failed", "无法编码节点加密密钥")
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".node-encryption-key-*")
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_write_failed", "无法创建节点加密密钥临时文件")
	}
	if err = temp.Chmod(0600); err == nil {
		_, err = temp.Write(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	if err == nil {
		err = temp.Sync()
	}
	closeErr := temp.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(temp.Name())
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_write_failed", "无法写入或持久化节点加密密钥")
	}
	defer func() {
		if cleanupErr := os.Remove(temp.Name()); cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
			resultErr = errs.Wrap(errors.Join(resultErr, cleanupErr), errs.Unavailable, "node_encryption_key_cleanup_failed", "无法清理节点加密密钥临时文件")
		}
	}()
	if err := os.Link(temp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_create_failed", "无法原子创建节点加密密钥文件")
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "node_encryption_key_sync_failed", "无法打开节点加密密钥目录进行持久化")
	}
	syncErr := directory.Sync()
	closeErr = directory.Close()
	if syncErr != nil || closeErr != nil {
		return nil, errs.Wrap(errors.Join(syncErr, closeErr), errs.Unavailable, "node_encryption_key_sync_failed", "无法持久化节点加密密钥目录，须保留现有文件后重试")
	}
	return loadEncryption(path)
}
