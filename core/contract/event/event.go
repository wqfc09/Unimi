// Package event 定义按资源序号投递的持久化事件。
package event

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	contractcrypto "github.com/wqfc09/unimi/core/contract/crypto"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// TypePattern 是事件名称的命名约束；规格中保留双段事件名。
const TypePattern = `^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`

// MaxProgressPerSecond 是每个长任务的进度事件频率上限。
const MaxProgressPerSecond = 1

// SignatureDomain 是事件签名使用的域分离字符串。
const SignatureDomain = "unimi.event.v1"

// SignatureAlgorithm 是事件签名使用的算法标识。
const SignatureAlgorithm = "Ed25519"

// SignatureMetadata 描述事件签名及其验证所需的公开元数据。
// Signature 使用标准 Base64 编码，KeyID 通常是节点公钥指纹或节点 ID。
type SignatureMetadata struct {
	Domain    string `json:"domain"`
	Algorithm string `json:"algorithm"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// EventSignature 是 SignatureMetadata 的语义别名。
type EventSignature = SignatureMetadata

// Event 仅保证同一资源内按 Seq 有序；Data 不得含秘密或大文件正文。
type Event struct {
	ID       ids.EventID `json:"id"`
	Type     string      `json:"type"`
	At       time.Time   `json:"at"`
	Node     string      `json:"node"`
	Op       ids.OpID    `json:"op,omitempty"`
	Resource string      `json:"resource"`
	Seq      int64       `json:"seq"`
	// ResourceVersion 允许事件携带不受 int64 限制的资源版本。
	ResourceVersion string             `json:"resource_version,omitempty"`
	Data            json.RawMessage    `json:"data"`
	Signature       *SignatureMetadata `json:"signature,omitempty"`
}

// MarshalJSON uses decimal strings for sequence values on the wire. Keeping
// this at the contract boundary prevents JavaScript/JSON number truncation.
func (e Event) MarshalJSON() ([]byte, error) {
	if e.Seq < 1 {
		return nil, errors.New("event sequence must be positive")
	}
	if e.ResourceVersion != "" && !decimalString.MatchString(e.ResourceVersion) {
		return nil, errors.New("event resource version must be a decimal string")
	}
	return json.Marshal(struct {
		ID              ids.EventID        `json:"id"`
		Type            string             `json:"type"`
		At              time.Time          `json:"at"`
		Node            string             `json:"node"`
		Op              ids.OpID           `json:"op,omitempty"`
		Resource        string             `json:"resource"`
		Seq             string             `json:"seq"`
		ResourceVersion string             `json:"resource_version,omitempty"`
		Data            json.RawMessage    `json:"data"`
		Signature       *SignatureMetadata `json:"signature,omitempty"`
	}{e.ID, e.Type, e.At, e.Node, e.Op, e.Resource, e.SeqString(), e.ResourceVersion, e.Data, e.Signature})
}

// UnmarshalJSON accepts only the protocol's quoted decimal sequence value.
func (e *Event) UnmarshalJSON(data []byte) error {
	var wire struct {
		ID              ids.EventID        `json:"id"`
		Type            string             `json:"type"`
		At              time.Time          `json:"at"`
		Node            string             `json:"node"`
		Op              ids.OpID           `json:"op,omitempty"`
		Resource        string             `json:"resource"`
		Seq             json.RawMessage    `json:"seq"`
		ResourceVersion string             `json:"resource_version,omitempty"`
		Data            json.RawMessage    `json:"data"`
		Signature       *SignatureMetadata `json:"signature,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var seq string
	if len(wire.Seq) == 0 || json.Unmarshal(wire.Seq, &seq) != nil || seq == "" {
		return errors.New("event sequence must be a decimal string")
	}
	parsed, err := strconv.ParseInt(seq, 10, 64)
	if err != nil || parsed < 1 || strconv.FormatInt(parsed, 10) != seq {
		return errors.New("event sequence is not a canonical positive int64 string")
	}
	if wire.ResourceVersion != "" && !decimalString.MatchString(wire.ResourceVersion) {
		return errors.New("event resource version must be a decimal string")
	}
	*e = Event{ID: wire.ID, Type: wire.Type, At: wire.At, Node: wire.Node, Op: wire.Op, Resource: wire.Resource, Seq: parsed, ResourceVersion: wire.ResourceVersion, Data: wire.Data, Signature: wire.Signature}
	return nil
}

// SignedView 是事件签名视图。Seq 和 ResourceVersion 使用字符串，避免
// JSON/JavaScript 及未来数据库迁移把大整数截断；旧 Event.Seq 保持 int64。
type SignedView struct {
	ID              ids.EventID     `json:"id"`
	Type            string          `json:"type"`
	At              time.Time       `json:"at"`
	Node            string          `json:"node"`
	Op              ids.OpID        `json:"op,omitempty"`
	Resource        string          `json:"resource"`
	Seq             string          `json:"seq"`
	ResourceVersion string          `json:"resource_version,omitempty"`
	Data            json.RawMessage `json:"data"`
}

// EventEnvelope 是事件签名的域分离外层。签名元数据本身不在被签名数据中。
type EventEnvelope struct {
	Domain string     `json:"domain"`
	Event  SignedView `json:"event"`
}

// SeqString 返回不受 int64 JSON 精度问题影响的序号文本。
func (e Event) SeqString() string { return strconv.FormatInt(e.Seq, 10) }

// SignedView 返回去除签名元数据的事件签名视图。
func (e Event) SignedView() SignedView {
	return SignedView{
		ID: e.ID, Type: e.Type, At: e.At, Node: e.Node, Op: e.Op,
		Resource: e.Resource, Seq: e.SeqString(), ResourceVersion: e.ResourceVersion,
		Data: e.Data,
	}
}

// SigningBytes 返回事件签名的 RFC 8785 JCS canonical bytes。
func (e Event) SigningBytes() ([]byte, error) {
	if err := e.validateForSigning(); err != nil {
		return nil, err
	}
	return e.SignedView().SigningBytes()
}

// SigningBytes 返回事件签名的 RFC 8785 JCS canonical bytes。
func SigningBytes(e Event) ([]byte, error) { return e.SigningBytes() }

// SigningBytes 返回已有字符串序号视图的 RFC 8785 JCS canonical bytes。
func (v SignedView) SigningBytes() ([]byte, error) {
	if v.Type == "" || !eventName.MatchString(v.Type) {
		return nil, errors.New("event type is invalid")
	}
	if v.Resource == "" || v.Seq == "" || v.Seq == "0" || !decimalString.MatchString(v.Seq) {
		return nil, errors.New("event resource and sequence are required")
	}
	if v.ResourceVersion != "" && !decimalString.MatchString(v.ResourceVersion) {
		return nil, errors.New("event resource version must be a decimal string")
	}
	if !json.Valid(v.Data) {
		return nil, errors.New("event data is not valid JSON")
	}
	wire, err := json.Marshal(EventEnvelope{Domain: SignatureDomain, Event: v})
	if err != nil {
		return nil, fmt.Errorf("marshal event signing envelope: %w", err)
	}
	return contractcrypto.Canonicalize(wire)
}

func (e Event) validateForSigning() error {
	if e.ID == "" || e.Type == "" || !eventName.MatchString(e.Type) {
		return errors.New("event type is invalid")
	}
	if e.At.IsZero() || e.Node == "" || e.Resource == "" {
		return errors.New("event timestamp, source node and resource are required")
	}
	if e.Seq < 1 {
		return errors.New("event sequence must be positive")
	}
	if e.ResourceVersion != "" && !decimalString.MatchString(e.ResourceVersion) {
		return errors.New("event resource version must be a decimal string")
	}
	if !json.Valid(e.Data) {
		return errors.New("event data is not valid JSON")
	}
	return nil
}

// Sign 使用 Ed25519 签署事件，并将签名元数据写入副本。
func (e Event) Sign(private ed25519.PrivateKey, keyID string) (Event, error) {
	if keyID == "" {
		return Event{}, errors.New("event signature key ID is required")
	}
	bytes, err := e.SigningBytes()
	if err != nil {
		return Event{}, err
	}
	signature, err := contractcrypto.SignCanonical(private, bytes)
	if err != nil {
		return Event{}, err
	}
	e.Signature = &SignatureMetadata{
		Domain: SignatureDomain, Algorithm: SignatureAlgorithm, KeyID: keyID,
		Signature: base64.StdEncoding.EncodeToString(signature),
	}
	return e, nil
}

// SignWithSigner 使用受保护的节点签名器签署事件，适配 nodekey.Key。
func (e Event) SignWithSigner(signer contractcrypto.Signer, keyID string) (Event, error) {
	if keyID == "" {
		return Event{}, errors.New("event signature key ID is required")
	}
	bytes, err := e.SigningBytes()
	if err != nil {
		return Event{}, err
	}
	signature, err := contractcrypto.SignWithSigner(signer, bytes)
	if err != nil {
		return Event{}, err
	}
	e.Signature = &SignatureMetadata{
		Domain: SignatureDomain, Algorithm: SignatureAlgorithm, KeyID: keyID,
		Signature: base64.StdEncoding.EncodeToString(signature),
	}
	return e, nil
}

// Verify 校验事件签名；事件自身的 Signature 字段不参与签名。
func (e Event) Verify(public ed25519.PublicKey) error {
	if e.Signature == nil {
		return errors.New("event signature is missing")
	}
	if e.Signature.Domain != SignatureDomain || e.Signature.Algorithm != SignatureAlgorithm || e.Signature.KeyID == "" {
		return errors.New("event signature metadata is invalid")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(e.Signature.Signature)
	if err != nil {
		return fmt.Errorf("decode event signature: %w", err)
	}
	bytes, err := e.SigningBytes()
	if err != nil {
		return err
	}
	return contractcrypto.VerifyCanonical(public, bytes, signature)
}

const (
	NodeStateChanged        = "node.state.changed"        // node.state.changed 事件。
	PluginStateChanged      = "plugin.state.changed"      // plugin.state.changed 事件。
	CapabilityChanged       = "capability.changed"        // capability.changed 事件。
	WorkStateChanged        = "work.state.changed"        // work.state.changed 事件。
	WorkProgress            = "work.progress"             // work.progress 事件。
	WorkspaceUpdated        = "workspace.updated"         // workspace.updated 事件。
	SnapshotCreated         = "snapshot.created"          // snapshot.created 事件。
	SnapshotPresent         = "snapshot.present"          // 节点自签的快照存在事实。
	SnapshotLocateRequested = "snapshot.locate.requested" // 按需询问快照位置，不是位置目录。
	SnapshotLocationChanged = "snapshot.location.changed" // snapshot.location.changed 事件。
	CandidateStateChanged   = "candidate.state.changed"   // candidate.state.changed 事件。
	ApprovalOpened          = "approval.opened"           // approval.opened 事件。
	ApprovalDecided         = "approval.decided"          // approval.decided 事件。
	ApprovalReviewed        = "approval.reviewed"         // approval.reviewed 事件。
	WorkspaceAttached       = "workspace.attached"        // workspace.attached 事件。
	WorkspaceDetached       = "workspace.detached"        // workspace.detached 事件。
	SnapshotBackfillChanged = "snapshot.backfill.changed" // snapshot.backfill.changed 事件。
	AgentThreadChanged      = "agent.thread.changed"      // agent.thread.changed 事件。
	AgentTurnChanged        = "agent.turn.changed"        // agent.turn.changed 事件。
	AgentItemAdded          = "agent.item.added"          // agent.item.added 事件。
	AgentRequestOpened      = "agent.request.opened"      // agent.request.opened 事件。
	AgentRequestResolved    = "agent.request.resolved"    // agent.request.resolved 事件。
	AuthorityLost           = "authority.lost"            // authority.lost 事件。
	AuthorityTempDesignated = "authority.temp_designated" // authority.temp_designated 事件。
	AuthorityRestored       = "authority.restored"        // authority.restored 事件。
	AuthorityPromoted       = "authority.promoted"        // authority.promoted 事件。
	ExecStarted             = "exec.started"              // exec.started 事件。
	ExecEnded               = "exec.ended"                // exec.ended 事件。
	ExecSync                = "exec.sync"                 // exec.sync 事件。
	AgentThreadCompleted    = "agent.thread.completed"    // agent.thread.completed 事件。
	SessionPacked           = "session.packed"            // session.packed 事件。
	SessionRestored         = "session.restored"          // session.restored 事件。
	JanitorFinished         = "janitor.finished"          // janitor.finished 事件。
	ConfigReloaded          = "config.reloaded"           // config.reloaded 事件。
	ClockSkew               = "clock.skew"                // clock.skew 事件。
)

var eventName = regexp.MustCompile(TypePattern)
var decimalString = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// Types 返回 Core 允许订阅的事件清单。
func Types() []string {
	return []string{
		NodeStateChanged, PluginStateChanged, CapabilityChanged, WorkStateChanged,
		WorkProgress, WorkspaceUpdated, SnapshotCreated, SnapshotPresent, SnapshotLocateRequested, SnapshotLocationChanged,
		CandidateStateChanged, ApprovalOpened, ApprovalDecided, ApprovalReviewed,
		WorkspaceAttached, WorkspaceDetached, SnapshotBackfillChanged, AgentThreadChanged,
		AgentTurnChanged, AgentItemAdded, AgentRequestOpened, AgentRequestResolved,
		AuthorityLost, AuthorityTempDesignated, AuthorityRestored, AuthorityPromoted,
		ExecStarted, ExecEnded, ExecSync, AgentThreadCompleted, SessionPacked,
		SessionRestored, JanitorFinished, ConfigReloaded, ClockSkew,
	}
}

// SubscriptionMatches 判断精确事件名或以 .* 结尾的事件前缀。
func SubscriptionMatches(pattern, typ string) bool {
	if pattern == typ {
		return true
	}
	return strings.HasSuffix(pattern, ".*") && strings.HasPrefix(typ, strings.TrimSuffix(pattern, "*"))
}

// ValidSubscriptionPattern 仅接受能命中封闭事件清单的模式。
func ValidSubscriptionPattern(pattern string) bool {
	if strings.HasSuffix(pattern, ".*") {
		base := strings.TrimSuffix(pattern, ".*")
		if !eventName.MatchString(base + ".event") {
			return false
		}
	} else if !eventName.MatchString(pattern) {
		return false
	}
	for _, typ := range Types() {
		if SubscriptionMatches(pattern, typ) {
			return true
		}
	}
	return false
}
