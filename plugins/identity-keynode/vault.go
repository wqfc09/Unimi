// Package keynode 提供单一密钥节点的本地加密存储；网络身份与授权由入口负责。
package keynode

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/wqfc09/unimi/core/contract/errs"
)

const maxVaultBytes = 16 << 20

type sealed struct {
	Nonce []byte `json:"nonce"`
	Data  []byte `json:"ciphertext"`
}

type envelope struct {
	Format   int    `json:"format"`
	Vault    string `json:"vault"`
	Revision uint64 `json:"revision"`
	Recovery sealed `json:"recovery"`
	Payload  sealed `json:"payload"`
}

// Vault 持有单写者锁及内存中的K；恢复R不由此对象保存。
type Vault struct {
	mu     sync.Mutex
	dir    string
	lock   *os.File
	key    []byte
	state  envelope
	values map[string][]byte
	closed bool
}

func random(n int) ([]byte, error) { b := make([]byte, n); _, err := rand.Read(b); return b, err }

func seal(key, plain, aad []byte) (sealed, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return sealed{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return sealed{}, err
	}
	nonce, err := random(aead.NonceSize())
	if err != nil {
		return sealed{}, err
	}
	return sealed{Nonce: nonce, Data: aead.Seal(nil, nonce, plain, aad)}, nil
}

func unseal(key []byte, value sealed, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(value.Nonce) != aead.NonceSize() {
		return nil, errors.New("invalid sealed value")
	}
	return aead.Open(nil, value.Nonce, value.Data, aad)
}

func (e envelope) aad(purpose string) []byte {
	// 恢复封装不依赖数据修订号；数据修订号由payload认证绑定。
	revision := e.Revision
	if purpose == "recovery" {
		revision = 0
	}
	var recovery *sealed
	if purpose == "payload" {
		recovery = &e.Recovery
	}
	b, _ := json.Marshal(struct {
		Domain   string  `json:"domain"`
		Vault    string  `json:"vault"`
		Revision uint64  `json:"revision"`
		Recovery *sealed `json:"recovery,omitempty"`
	}{"unimi.keynode.v1." + purpose, e.Vault, revision, recovery})
	return b
}

var secretRef = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

func encodePayload(e *envelope, key []byte, values map[string][]byte) error {
	plain, err := json.Marshal(values)
	if err != nil {
		return err
	}
	defer clear(plain)
	if len(plain) > maxVaultBytes/2 {
		return errs.New(errs.Precondition, "vault_capacity", "密钥库超过当前容量上限")
	}
	e.Payload, err = seal(key, plain, e.aad("payload"))
	return err
}

func decodeEnvelope(data []byte) (envelope, error) {
	var e envelope
	if len(data) > maxVaultBytes || json.Unmarshal(data, &e) != nil || e.Format != 1 || e.Revision == 0 {
		return e, errs.New(errs.InvalidInput, "vault_format_invalid", "密钥库格式无效")
	}
	id, err := hex.DecodeString(e.Vault)
	if err != nil || len(id) != 16 {
		return e, errs.New(errs.InvalidInput, "vault_id_invalid", "密钥库标识无效")
	}
	return e, nil
}

func decodePayload(e envelope, key []byte) (map[string][]byte, error) {
	plain, err := unseal(key, e.Payload, e.aad("payload"))
	if err != nil {
		return nil, errs.New(errs.PermissionDenied, "vault_integrity_failed", "密钥库解密或完整性验证失败")
	}
	defer clear(plain)
	var values map[string][]byte
	if json.Unmarshal(plain, &values) != nil || values == nil {
		return nil, errs.New(errs.InvalidInput, "vault_payload_invalid", "密钥库内容格式无效")
	}
	for ref, value := range values {
		if !secretRef.MatchString(ref) || len(value) > 1<<20 {
			return nil, errs.New(errs.InvalidInput, "vault_payload_invalid", "密钥库引用或大小无效")
		}
	}
	return values, nil
}

// Initialize 只创建新的目录，返回一次性恢复R；调用者负责通过专用通道交付给用户。
func Initialize(dir string) (string, error) { return initialize(dir, nil) }

// InitializeWithDelivery 在安装密钥库前交付R；交付失败时不会安装密钥库。
func InitializeWithDelivery(dir string, deliver func(string) error) error {
	if deliver == nil {
		return errs.New(errs.InvalidInput, "recovery_delivery_required", "初始化需要恢复材料交付通道")
	}
	_, err := initialize(dir, deliver)
	return err
}

func initialize(dir string, deliver func(string) error) (string, error) {
	if err := newDestination(dir); err != nil {
		return "", err
	}
	key, err := random(32)
	if err != nil {
		return "", err
	}
	defer clear(key)
	recovery, err := random(32)
	if err != nil {
		return "", err
	}
	defer clear(recovery)
	id, err := random(16)
	if err != nil {
		return "", err
	}
	e := envelope{Format: 1, Vault: hex.EncodeToString(id), Revision: 1}
	e.Recovery, err = seal(recovery, key, e.aad("recovery"))
	if err != nil {
		return "", err
	}
	if err := encodePayload(&e, key, map[string][]byte{}); err != nil {
		return "", err
	}
	code := "unimi-recovery:v1:" + e.Vault + ":" + base64.RawURLEncoding.EncodeToString(recovery)
	// 落盘确认失败也返回恢复材料，由初始化入口保密交付并报告实际错误。
	if deliver != nil {
		if err := deliver(code); err != nil {
			return "", err
		}
	}
	err = install(dir, key, e)
	if err != nil && errs.Normalize(err).Code != errs.UnknownOutcome {
		return "", err
	}
	return code, err
}

// Recover 从恢复R和密文备份创建全新目录；不覆盖任何已有密钥库。
func Recover(dir string, backup []byte, recovery string) error {
	e, err := decodeEnvelope(backup)
	if err != nil {
		return err
	}
	parts := strings.Split(recovery, ":")
	if len(parts) != 4 || parts[0] != "unimi-recovery" || parts[1] != "v1" || parts[2] != e.Vault {
		return errs.New(errs.PermissionDenied, "recovery_key_invalid", "恢复密钥与密钥库不匹配")
	}
	r, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(r) != 32 {
		return errs.New(errs.PermissionDenied, "recovery_key_invalid", "恢复密钥无效")
	}
	defer clear(r)
	key, err := unseal(r, e.Recovery, e.aad("recovery"))
	if err != nil || len(key) != 32 {
		return errs.New(errs.PermissionDenied, "recovery_key_invalid", "恢复密钥验证失败")
	}
	defer clear(key)
	values, err := decodePayload(e, key)
	if err != nil {
		return err
	}
	for _, value := range values {
		clear(value)
	}
	return install(dir, key, e)
}

func newDestination(dir string) error {
	if !filepath.IsAbs(dir) {
		return errs.New(errs.InvalidInput, "vault_path_required", "密钥库需要明确绝对路径")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return errs.New(errs.Conflict, "vault_path_exists", "已有目录不能被初始化或恢复覆盖")
	}
	return nil
}

func install(dir string, key []byte, e envelope) error {
	if err := newDestination(dir); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".unimi-keynode-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	for name, content := range map[string][]byte{"runtime.key": key, "vault.enc": data} {
		if err := writeNew(filepath.Join(stage, name), content); err != nil {
			return err
		}
	}
	if err := syncDir(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, dir); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return uncertain(err)
	}
	return nil
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	return errors.Join(writeErr, f.Close())
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	return errors.Join(err, f.Close())
}

func private(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 != 0 || (directory && !info.IsDir()) || (!directory && !info.Mode().IsRegular()) {
		return errs.New(errs.PermissionDenied, "vault_permissions_invalid", "密钥库目录和文件必须仅所属用户可访问，且不能使用符号链接")
	}
	return nil
}

// Open 自动读取本机受限K；锁在Close之前保持，防止两个进程覆写各自的旧快照。
func Open(dir string) (*Vault, error) {
	if !filepath.IsAbs(dir) {
		return nil, errs.New(errs.InvalidInput, "vault_path_required", "密钥库需要明确绝对路径")
	}
	if err := private(dir, true); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = lock.Close()
		}
	}()
	if err := private(filepath.Join(dir, "writer.lock"), false); err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errs.New(errs.Conflict, "vault_in_use", "密钥库已由其他实例打开")
	}
	for _, name := range []string{"runtime.key", "vault.enc"} {
		if err := private(filepath.Join(dir, name), false); err != nil {
			return nil, err
		}
	}
	keyFile, err := os.Open(filepath.Join(dir, "runtime.key"))
	if err != nil {
		return nil, err
	}
	key, err := io.ReadAll(io.LimitReader(keyFile, 33))
	err = errors.Join(err, keyFile.Close())
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			clear(key)
		}
	}()
	if len(key) != 32 {
		return nil, errs.New(errs.InvalidInput, "runtime_key_invalid", "本地运行密钥格式无效")
	}
	f, err := os.Open(filepath.Join(dir, "vault.enc"))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxVaultBytes+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	e, err := decodeEnvelope(data)
	if err != nil {
		return nil, err
	}
	values, err := decodePayload(e, key)
	if err != nil {
		return nil, err
	}
	keep = true
	return &Vault{dir: dir, lock: lock, key: key, state: e, values: values}, nil
}

func uncertain(err error) error {
	e := errs.Wrap(err, errs.UnknownOutcome, "vault_durability_unknown", "密钥库写入后无法确认持久性，请重新核验原结果")
	e.SideEffect = errs.SideEffectPossible
	return e
}

func (v *Vault) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.closed {
		return errs.New(errs.Unavailable, "vault_closed", "密钥库已关闭")
	}
	return nil
}

func (v *Vault) Get(ctx context.Context, ref string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	value, ok := v.values[ref]
	if !ok {
		return nil, errs.New(errs.NotFound, "secret_not_found", "秘密引用不存在")
	}
	return append([]byte(nil), value...), nil
}

func (v *Vault) Set(ctx context.Context, ref string, value []byte) error {
	return v.change(ctx, ref, value, false)
}
func (v *Vault) Delete(ctx context.Context, ref string) error { return v.change(ctx, ref, nil, true) }

func (v *Vault) change(ctx context.Context, ref string, value []byte, remove bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.check(ctx); err != nil {
		return err
	}
	if !secretRef.MatchString(ref) || len(value) > 1<<20 {
		return errs.New(errs.InvalidInput, "secret_input_invalid", "秘密引用或大小无效")
	}
	if remove {
		if _, ok := v.values[ref]; !ok {
			return nil
		}
	}
	next := make(map[string][]byte, len(v.values)+1)
	for name, old := range v.values {
		next[name] = old
	}
	if remove {
		delete(next, ref)
	} else {
		next[ref] = append([]byte(nil), value...)
	}
	e := v.state
	if e.Revision == ^uint64(0) {
		return errs.New(errs.Precondition, "vault_revision_exhausted", "密钥库版本已达上限")
	}
	e.Revision++
	if err := encodePayload(&e, v.key, next); err != nil {
		return err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(v.dir, ".vault-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(v.dir, "vault.enc")); err != nil {
		return err
	}
	if old := v.values[ref]; old != nil {
		clear(old)
	}
	v.values, v.state = next, e
	if err = syncDir(v.dir); err != nil {
		return uncertain(err)
	}
	return nil
}

func (v *Vault) List(ctx context.Context, prefix string) ([]string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	refs := []string{}
	for ref := range v.values {
		if strings.HasPrefix(ref, prefix) {
			refs = append(refs, ref)
		}
	}
	sort.Strings(refs)
	return refs, nil
}

// Backup 返回密文与恢复封装，不含运行K或恢复R。
func (v *Vault) Backup(ctx context.Context) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return json.Marshal(v.state)
}

func (v *Vault) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil
	}
	v.closed = true
	clear(v.key)
	for _, value := range v.values {
		clear(value)
	}
	v.values = nil
	return v.lock.Close()
}
