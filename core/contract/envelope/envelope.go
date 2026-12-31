// Package envelope 定义节点之间的 v1 消息与同步载荷；不包含网络或验签实现。
package envelope

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// Version 是信封协议版本。
const Version = 1

// MaxBodyBytes 是节点信封 body 的大小上限。
const MaxBodyBytes = 1 << 20

// Type 是消息种类。
type Type string

const (
	Hello    Type = "hello"   // 发起握手。
	Welcome  Type = "welcome" // 应答握手。
	Proof    Type = "proof"   // 首次请求前证明持有私钥。
	Request  Type = "req"     // 操作请求。
	Response Type = "res"     // 操作结果。
	Event    Type = "event"   // 持久化资源事件。
	Stream   Type = "stream"  // 可丢失的流式片段。
	Ack      Type = "ack"     // 确认事件或流片段。
	Ping     Type = "ping"    // 保活探测。
	Pong     Type = "pong"    // 保活应答。
)

// Message 是所有消息共用的信封；Body 由 Type 决定，未知字段必须忽略。
type Message struct {
	Version   int             `json:"v"`
	Type      Type            `json:"type"`
	ID        ids.MessageID   `json:"id"`
	Op        ids.OpID        `json:"op,omitempty"`
	Parent    ids.OpID        `json:"parent,omitempty"`
	From      string          `json:"from"`
	To        string          `json:"to"`
	Principal string          `json:"principal,omitempty"`
	Deadline  time.Time       `json:"deadline,omitzero"`
	ReplyTo   ids.MessageID   `json:"reply_to,omitempty"`
	Body      json.RawMessage `json:"body"`
}

// HelloBody 包含发送时本机毫秒时间与发起方随机数。
type HelloBody struct {
	Node     string   `json:"node"`
	Pubkey   string   `json:"pubkey"`
	Contract string   `json:"contract"`
	Features []string `json:"features"`
	Now      int64    `json:"now"`
	NonceB   string   `json:"nonce_b"`
	Sig      string   `json:"sig"`
}

// WelcomeBody 证明对方随机数，并提供应答方随机数。
type WelcomeBody struct {
	Node          string   `json:"node"`
	Pubkey        string   `json:"pubkey"`
	Contract      string   `json:"contract"`
	Features      []string `json:"features"`
	Now           int64    `json:"now"`
	NonceA        string   `json:"nonce_a"`
	SigOverNonceB string   `json:"sig_over_nonce_b"`
}

// ProofBody 证明应答方随机数，必须在首条请求前发送。
type ProofBody struct {
	SigOverNonceA string `json:"sig_over_nonce_a"`
}

// RequestBody 是节点间操作调用参数。
type RequestBody struct {
	Name           string          `json:"name"`
	Args           json.RawMessage `json:"args"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

// ResponseBody 的 Error 放公开错误对象，外层 error 字段构成统一投影。
type ResponseBody struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *errs.Public    `json:"error,omitempty"`
}

// StreamBody 是独立流的一段，可丢失；Chunk 使用原始 JSON 保留载荷类型。
type StreamBody struct {
	Stream string          `json:"stream"`
	Cursor string          `json:"cursor"`
	Chunk  json.RawMessage `json:"chunk"`
	EOF    bool            `json:"eof"`
}

// AckEvent 确认事件已经验签并成功应用到指定连续序号。
type AckEvent struct {
	SourceNode string `json:"source_node"`
	ResourceID string `json:"resource_id"`
	AppliedSeq int64  `json:"-"`
}

// EventAck 是 AckEvent 的语义别名。
type EventAck = AckEvent

// MarshalJSON keeps applied_seq as a decimal string on the wire.
func (a AckEvent) MarshalJSON() ([]byte, error) {
	if a.AppliedSeq < 1 || a.SourceNode == "" || a.ResourceID == "" {
		return nil, errors.New("invalid event acknowledgement")
	}
	return json.Marshal(struct {
		SourceNode string `json:"source_node"`
		ResourceID string `json:"resource_id"`
		AppliedSeq string `json:"applied_seq"`
	}{a.SourceNode, a.ResourceID, strconv.FormatInt(a.AppliedSeq, 10)})
}

func (a *AckEvent) UnmarshalJSON(data []byte) error {
	var wire struct {
		SourceNode string `json:"source_node"`
		ResourceID string `json:"resource_id"`
		AppliedSeq string `json:"applied_seq"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.SourceNode == "" || wire.ResourceID == "" || wire.AppliedSeq == "" {
		return errors.New("invalid event acknowledgement")
	}
	seq, err := strconv.ParseInt(wire.AppliedSeq, 10, 64)
	if err != nil || seq < 1 || strconv.FormatInt(seq, 10) != wire.AppliedSeq {
		return errors.New("applied_seq must be a canonical positive decimal string")
	}
	*a = AckEvent{SourceNode: wire.SourceNode, ResourceID: wire.ResourceID, AppliedSeq: seq}
	return nil
}

// StreamAck is reserved for the stream protocol; MVP does not generate it.
type StreamAck struct {
	Stream string `json:"stream"`
	Cursor string `json:"cursor"`
}

// AckBody confirms applied events (and, when implemented, stream cursors).
type AckBody struct {
	Events  []AckEvent  `json:"events,omitempty"`
	Streams []StreamAck `json:"streams,omitempty"`
}

// EmptyBody 是 ping 与 pong 的空载荷。
type EmptyBody struct{}

const (
	SyncSummary = "sync.summary" // 状态摘要内部操作。
	SyncPull    = "sync.pull"    // 缺失事件追补内部操作。
	SyncResync  = "sync.resync"  // 完整资源重同步内部操作。
	// SnapshotFetch is a narrowly allowlisted source-side transfer request.
	// It is not part of the generic sync event stream.
	SnapshotFetch   = "snapshot.fetch"
	SnapshotInspect = "snapshot.inspect"
)

// Summary 是各复制资源的最新序号摘要。
type Summary struct {
	Node        string                `json:"node"`
	At          time.Time             `json:"at"`
	Versions    map[string]int64      `json:"versions"`
	PeersHealth map[string]PeerHealth `json:"peers_health"`
}

func (s Summary) MarshalJSON() ([]byte, error) {
	versions := make(map[string]string, len(s.Versions))
	for resource, seq := range s.Versions {
		if seq < 0 {
			return nil, errors.New("summary sequence cannot be negative")
		}
		versions[resource] = strconv.FormatInt(seq, 10)
	}
	return json.Marshal(struct {
		Node        string                `json:"node"`
		At          time.Time             `json:"at"`
		Versions    map[string]string     `json:"versions"`
		PeersHealth map[string]PeerHealth `json:"peers_health"`
	}{s.Node, s.At, versions, s.PeersHealth})
}

func (s *Summary) UnmarshalJSON(data []byte) error {
	var wire struct {
		Node        string                `json:"node"`
		At          time.Time             `json:"at"`
		Versions    map[string]string     `json:"versions"`
		PeersHealth map[string]PeerHealth `json:"peers_health"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	versions := make(map[string]int64, len(wire.Versions))
	for resource, raw := range wire.Versions {
		seq, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seq < 0 || strconv.FormatInt(seq, 10) != raw {
			return errors.New("summary sequence must be a canonical non-negative decimal string")
		}
		versions[resource] = seq
	}
	*s = Summary{Node: wire.Node, At: wire.At, Versions: versions, PeersHealth: wire.PeersHealth}
	return nil
}

// PeerHealth 是源节点最近观察到的邻居健康状态。
type PeerHealth struct {
	State    string    `json:"state"`
	LastSeen time.Time `json:"last_seen"`
}

// Pull 请求 since 之后的资源事件。
type Pull struct {
	ResourceIDs []string         `json:"resource_ids"`
	Since       map[string]int64 `json:"since"`
}

func (p Pull) MarshalJSON() ([]byte, error) {
	since := make(map[string]string, len(p.Since))
	for resource, seq := range p.Since {
		if seq < 0 {
			return nil, errors.New("pull sequence cannot be negative")
		}
		since[resource] = strconv.FormatInt(seq, 10)
	}
	return json.Marshal(struct {
		ResourceIDs []string          `json:"resource_ids"`
		Since       map[string]string `json:"since"`
	}{p.ResourceIDs, since})
}

func (p *Pull) UnmarshalJSON(data []byte) error {
	var wire struct {
		ResourceIDs []string          `json:"resource_ids"`
		Since       map[string]string `json:"since"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	since := make(map[string]int64, len(wire.Since))
	for resource, raw := range wire.Since {
		seq, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seq < 0 || strconv.FormatInt(seq, 10) != raw {
			return errors.New("pull sequence must be a canonical non-negative decimal string")
		}
		since[resource] = seq
	}
	*p = Pull{ResourceIDs: wire.ResourceIDs, Since: since}
	return nil
}

// Resync 请求指定资源的完整当前状态。
type Resync struct {
	ResourceID string `json:"resource_id"`
}
