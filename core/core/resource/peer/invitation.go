package peer

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/store"
)

const MaxInvitationTTL = 10 * time.Minute

// Invitation 是秘密响应。仅通过 Encode 显式输出邀请码，普通格式化和 JSON 均禁止泄露。
type Invitation struct {
	id          string
	principal   string
	address     string
	fingerprint string
	credential  string
	expiresAt   int64
}

func (Invitation) Format(s fmt.State, _ rune) { _, _ = fmt.Fprint(s, "[redacted invitation]") }
func (Invitation) MarshalJSON() ([]byte, error) {
	return nil, errs.New(errs.InvalidInput, "invitation_secret_not_serializable", "邀请码必须经独立秘密响应入口输出")
}

type invitationWire struct {
	ID          string `json:"id"`
	Principal   string `json:"principal"`
	Address     string `json:"address"`
	Fingerprint string `json:"fingerprint"`
	Credential  string `json:"credential"`
	ExpiresAt   int64  `json:"expires_at"`
}

// Encode 仅供私有、已认证且不记录完整响应的入口使用。
func (i Invitation) Encode() string {
	data, _ := json.Marshal(invitationWire{i.id, i.principal, i.address, i.fingerprint, i.credential, i.expiresAt})
	return "unimi-join:" + base64.RawURLEncoding.EncodeToString(data)
}
func (i Invitation) Address() string      { return i.address }
func (i Invitation) Principal() string    { return i.principal }
func (i Invitation) Fingerprint() string  { return i.fingerprint }
func (i Invitation) ExpiresAt() time.Time { return time.UnixMilli(i.expiresAt).UTC() }

func validAddress(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// ParseInvitation 只解析凭据；信任由 TLS 公钥钉扎和配对回执确定。
func ParseInvitation(code string) (Invitation, error) {
	raw, ok := strings.CutPrefix(code, "unimi-join:")
	if !ok || len(raw) > 8192 {
		return Invitation{}, errs.New(errs.InvalidInput, "invitation_invalid", "邀请码格式无效")
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return Invitation{}, errs.New(errs.InvalidInput, "invitation_invalid", "邀请码格式无效")
	}
	var wire invitationWire
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	decodeErr := decoder.Decode(&wire)
	idKind, _, idErr := ids.Parse(wire.ID)
	principalKind, _, principalErr := ids.Parse(wire.Principal)
	fingerprint, fingerprintOK := strings.CutPrefix(wire.Fingerprint, "sha256:")
	fingerprintBytes, fingerprintErr := base64.RawURLEncoding.Strict().DecodeString(fingerprint)
	if decodeErr != nil || decoder.Decode(new(any)) != io.EOF || idErr != nil || idKind != ids.KindMessage || principalErr != nil || principalKind != ids.KindPrincipal || !validAddress(wire.Address) || !fingerprintOK || fingerprintErr != nil || len(fingerprintBytes) != 32 || wire.ExpiresAt <= 0 {
		return Invitation{}, errs.New(errs.InvalidInput, "invitation_invalid", "邀请码格式无效")
	}
	token, err := base64.RawURLEncoding.Strict().DecodeString(wire.Credential)
	if err != nil || len(token) != 32 {
		return Invitation{}, errs.New(errs.InvalidInput, "invitation_invalid", "邀请码凭据无效")
	}
	return Invitation{wire.ID, wire.Principal, wire.Address, wire.Fingerprint, wire.Credential, wire.ExpiresAt}, nil
}

// Claim 证明加入节点持有其私钥；共享 Principal 必须由两端显式确认。
type Claim struct {
	InvitationID       string `json:"invitation_id"`
	InviterFingerprint string `json:"inviter_fingerprint"`
	Principal          string `json:"principal"`
	Node               Card   `json:"node"`
	Nonce              string `json:"nonce"`
	Signature          string `json:"signature"`
}

// Receipt 是公开且可持久化的双端身份绑定；它不授予用户委托权限。
type Receipt struct {
	Claim     Claim  `json:"claim"`
	Inviter   Card   `json:"inviter"`
	PairedAt  int64  `json:"paired_at"`
	Signature string `json:"signature"`
}

func claimBytes(claim Claim, credential string) []byte {
	claim.Signature = ""
	data, _ := json.Marshal(struct {
		Domain     string `json:"domain"`
		Claim      Claim  `json:"claim"`
		Credential string `json:"credential"`
	}{"unimi.node-pairing.claim.v1", claim, credential})
	return data
}
func receiptBytes(receipt Receipt) []byte {
	receipt.Signature = ""
	data, _ := json.Marshal(struct {
		Domain  string  `json:"domain"`
		Receipt Receipt `json:"receipt"`
	}{"unimi.node-pairing.receipt.v1", receipt})
	return data
}
func sign(key *nodekey.Key, data []byte) string {
	return base64.StdEncoding.EncodeToString(key.Sign(data))
}
func verify(public string, data []byte, sig string) error {
	raw, err := base64.StdEncoding.Strict().DecodeString(sig)
	if err != nil {
		return errs.New(errs.PermissionDenied, "node_signature_invalid", "节点签名无效")
	}
	return nodekey.Verify(public, data, raw)
}
func randomToken() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func MakeClaim(invitation Invitation, principal string, card Card, key *nodekey.Key) (Claim, error) {
	if err := card.validate(); err != nil {
		return Claim{}, err
	}
	if principal == "" || principal != invitation.principal || key == nil || card.PublicKey != key.Public() {
		return Claim{}, errs.New(errs.InvalidInput, "pairing_identity_invalid", "加入节点身份或签名密钥不匹配")
	}
	nonce, err := randomToken()
	if err != nil {
		return Claim{}, err
	}
	claim := Claim{InvitationID: invitation.id, InviterFingerprint: invitation.fingerprint, Principal: principal, Node: card, Nonce: nonce}
	claim.Signature = sign(key, claimBytes(claim, invitation.credential))
	return claim, nil
}

// Invitations 属于单个 Core 生命周期；NewInvitations 在启动时使未完成邀请码失效。
type Invitations struct {
	mu      sync.Mutex
	state   *store.Store
	card    Card
	key     *nodekey.Key
	pending map[string]Invitation
	now     func() time.Time
}

func NewInvitations(ctx context.Context, state *store.Store, card Card, key *nodekey.Key) (*Invitations, error) {
	if err := card.validate(); err != nil {
		return nil, err
	}
	if state == nil || key == nil || key.Public() != card.PublicKey {
		return nil, errs.New(errs.InvalidInput, "pairing_identity_invalid", "需要本机数据库及匹配的节点签名密钥")
	}
	var self string
	if err := state.DB().QueryRowContext(ctx, `SELECT pubkey FROM res_node WHERE id=? AND is_self=1 AND state='trusted'`, card.Node).Scan(&self); err != nil {
		return nil, err
	}
	if self != card.PublicKey {
		return nil, errs.New(errs.Conflict, "pairing_identity_conflict", "本机持久身份与签名密钥不匹配")
	}
	if _, err := state.DB().ExecContext(ctx, `UPDATE pairing_invitation SET state='expired' WHERE state='pending'`); err != nil {
		return nil, err
	}
	return &Invitations{state: state, card: card, key: key, pending: map[string]Invitation{}, now: time.Now}, nil
}

// Issue 使用独立的内存幂等响应；同一旧键永远不会自动生成第二个邀请码。
func (m *Invitations) Issue(ctx context.Context, principal, requestKey, address string, ttl time.Duration) (Invitation, error) {
	kind, _, idErr := ids.Parse(principal)
	if idErr != nil || kind != ids.KindPrincipal || requestKey == "" || !validAddress(address) || ttl <= 0 || ttl > MaxInvitationTTL {
		return Invitation{}, errs.New(errs.InvalidInput, "invitation_input_invalid", "需要身份、幂等键、HTTPS 地址及不超过十分钟的有效期")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, invitation := range m.pending {
		if m.now().UnixMilli() >= invitation.expiresAt {
			delete(m.pending, id)
		}
	}
	var result Invitation
	err := m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := principalExists(ctx, tx, principal); err != nil {
			return err
		}
		var id, state, previousAddress string
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT id,state,address,expires_at FROM pairing_invitation WHERE principal=? AND request_key=?`, principal, requestKey).Scan(&id, &state, &previousAddress, &expires)
		if err == nil {
			if address != previousAddress {
				return errs.New(errs.Conflict, "idempotency_conflict", "同一邀请码请求键的地址不同")
			}
			if state == "used" {
				return errs.New(errs.Precondition, "invitation_used", "邀请码已完成配对")
			}
			invitation, present := m.pending[id]
			if state != "pending" || !present || m.now().UnixMilli() >= expires {
				delete(m.pending, id)
				return expiredInvitation()
			}
			result = invitation
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		credential, err := randomToken()
		if err != nil {
			return err
		}
		fingerprint, err := Fingerprint(m.card.PublicKey)
		if err != nil {
			return err
		}
		result = Invitation{string(ids.NewMessage()), principal, address, fingerprint, credential, m.now().Add(ttl).UnixMilli()}
		_, err = tx.ExecContext(ctx, `INSERT INTO pairing_invitation(principal,request_key,id,address,expires_at,state) VALUES(?,?,?,?,?,'pending')`, principal, requestKey, result.id, address, result.expiresAt)
		return err
	})
	if err == nil {
		m.pending[result.id] = result
	}
	return result, err
}

func expiredInvitation() error {
	return errs.New(errs.Precondition, "invitation_expired", "邀请码已过期或生成节点已重启，请用新请求生成")
}

// Consume 在同一事务内建立一次信任并保存公开回执；同一签名 Claim 可重取回执恢复中断。
func (m *Invitations) Consume(ctx context.Context, invitation Invitation, claim Claim) (Receipt, error) {
	if err := claim.Node.validate(); err != nil {
		return Receipt{}, err
	}
	fingerprint, err := Fingerprint(m.card.PublicKey)
	if err != nil {
		return Receipt{}, err
	}
	if invitation.fingerprint != fingerprint || claim.InviterFingerprint != fingerprint || claim.InvitationID != invitation.id || claim.Principal != invitation.principal || claim.Nonce == "" || claim.Node.Node == m.card.Node {
		return Receipt{}, errs.New(errs.PermissionDenied, "pairing_claim_invalid", "配对身份与邀请码不匹配")
	}
	if err := verify(claim.Node.PublicKey, claimBytes(claim, invitation.credential), claim.Signature); err != nil {
		return Receipt{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var receipt Receipt
	err = m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var principal, state, storedClaim string
		var storedReceipt sql.NullString
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT principal,state,COALESCE(claim,''),receipt,expires_at FROM pairing_invitation WHERE id=?`, invitation.id).Scan(&principal, &state, &storedClaim, &storedReceipt, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return expiredInvitation()
		}
		if err != nil {
			return err
		}
		if principal != claim.Principal || principal != invitation.principal {
			return errs.New(errs.Conflict, "pairing_principal_conflict", "两端共享身份不同，禁止自动合并")
		}
		encodedClaim, _ := json.Marshal(claim)
		if state == "used" {
			if storedClaim != string(encodedClaim) {
				return errs.New(errs.Precondition, "invitation_used", "邀请码已经由其他配对声明使用")
			}
			return json.Unmarshal([]byte(storedReceipt.String), &receipt)
		}
		pending, present := m.pending[invitation.id]
		if state != "pending" || !present || m.now().UnixMilli() >= expires {
			delete(m.pending, invitation.id)
			return expiredInvitation()
		}
		if subtle.ConstantTimeCompare([]byte(pending.credential), []byte(invitation.credential)) != 1 {
			return errs.New(errs.PermissionDenied, "invitation_credential_invalid", "邀请码凭据无效")
		}
		if err := saveTrust(ctx, tx, claim.Node); err != nil {
			return err
		}
		receipt = Receipt{Claim: claim, Inviter: m.card, PairedAt: m.now().UnixMilli()}
		receipt.Signature = sign(m.key, receiptBytes(receipt))
		encodedReceipt, _ := json.Marshal(receipt)
		_, err = tx.ExecContext(ctx, `UPDATE pairing_invitation SET state='used',claim=?,receipt=? WHERE id=?`, string(encodedClaim), string(encodedReceipt), invitation.id)
		return err
	})
	if err == nil {
		delete(m.pending, invitation.id)
	}
	return receipt, err
}

// Confirm 在加入节点核对原 Claim、邀请码公钥指纹及回执签名后保存另一端身份。
func (m *Invitations) Confirm(ctx context.Context, invitation Invitation, original Claim, receipt Receipt) error {
	if original.Node != m.card {
		return errs.New(errs.PermissionDenied, "pairing_receipt_invalid", "配对回执与本机身份不匹配")
	}
	if err := verifyReceipt(invitation, original, receipt); err != nil {
		return err
	}
	return m.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := principalExists(ctx, tx, original.Principal); err != nil {
			return err
		}
		return saveTrust(ctx, tx, receipt.Inviter)
	})
}

func verifyReceipt(invitation Invitation, original Claim, receipt Receipt) error {
	if err := receipt.Inviter.validate(); err != nil {
		return err
	}
	fingerprint, err := Fingerprint(receipt.Inviter.PublicKey)
	if err != nil {
		return err
	}
	expected, _ := json.Marshal(original)
	actual, _ := json.Marshal(receipt.Claim)
	if string(expected) != string(actual) || original.Principal != invitation.principal || original.InvitationID != invitation.id || original.InviterFingerprint != invitation.fingerprint || fingerprint != invitation.fingerprint {
		return errs.New(errs.PermissionDenied, "pairing_receipt_invalid", "配对回执与本机原始声明或公钥指纹不匹配")
	}
	if err := verify(receipt.Inviter.PublicKey, receiptBytes(receipt), receipt.Signature); err != nil {
		return err
	}
	return nil
}
