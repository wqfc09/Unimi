package peer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
)

const handshakeTTL = time.Minute
const replayTTL = 10 * time.Minute

// Session 只证明节点身份；Principal 和资源授权仍由接收节点逐次判断。
type Session struct {
	Node      string
	PublicKey string
	Contract  string
	Features  []string
	ClockSkew time.Duration
}

// Handshakes 属于一个 Core 进程，所有连接共用其 Hello 重放窗口。
type Handshakes struct {
	card     Card
	key      *nodekey.Key
	trust    *Trust
	contract string
	features []string
	mu       sync.Mutex
	seen     map[string]time.Time
	now      func() time.Time
}

// Handshake 是单条连接的单向状态机；失败后调用方必须关闭该连接。
type Handshake struct {
	mu      sync.Mutex
	manager *Handshakes
	hello   envelope.Message
	welcome envelope.Message
	started time.Time
	stage   string
	session Session
}

func NewHandshakes(card Card, key *nodekey.Key, trust *Trust, contract string, features []string) (*Handshakes, error) {
	if err := card.validate(); err != nil {
		return nil, err
	}
	if key == nil || key.Public() != card.PublicKey || trust == nil || trust.state == nil || contract == "" {
		return nil, errs.New(errs.InvalidInput, "handshake_config_invalid", "握手需要匹配的本机身份、信任表与契约版本")
	}
	return &Handshakes{card: card, key: key, trust: trust, contract: contract, features: canonicalFeatures(features), seen: map[string]time.Time{}, now: time.Now}, nil
}

func canonicalFeatures(features []string) []string {
	result := append([]string{}, features...)
	slices.Sort(result)
	return slices.Compact(result)
}

func (m *Handshakes) featureSnapshot() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.features...)
}

type signatureFrame struct {
	Version int           `json:"v"`
	Type    envelope.Type `json:"type"`
	ID      ids.MessageID `json:"id"`
	From    string        `json:"from"`
	To      string        `json:"to"`
	ReplyTo ids.MessageID `json:"reply_to"`
	Body    any           `json:"body"`
}

func frame(message envelope.Message, unsigned bool) (signatureFrame, error) {
	var body any
	switch message.Type {
	case envelope.Hello:
		var value envelope.HelloBody
		if err := json.Unmarshal(message.Body, &value); err != nil {
			return signatureFrame{}, err
		}
		if unsigned {
			value.Sig = ""
		}
		body = value
	case envelope.Welcome:
		var value envelope.WelcomeBody
		if err := json.Unmarshal(message.Body, &value); err != nil {
			return signatureFrame{}, err
		}
		if unsigned {
			value.SigOverNonceB = ""
		}
		body = value
	case envelope.Proof:
		var value envelope.ProofBody
		if err := json.Unmarshal(message.Body, &value); err != nil {
			return signatureFrame{}, err
		}
		if unsigned {
			value.SigOverNonceA = ""
		}
		body = value
	default:
		return signatureFrame{}, invalidHandshake()
	}
	return signatureFrame{message.Version, message.Type, message.ID, message.From, message.To, message.ReplyTo, body}, nil
}

func signatureBytes(message envelope.Message, hello, welcome *envelope.Message) ([]byte, error) {
	current, err := frame(message, true)
	if err != nil {
		return nil, err
	}
	var priorHello, priorWelcome *signatureFrame
	if hello != nil {
		value, err := frame(*hello, false)
		if err != nil {
			return nil, err
		}
		priorHello = &value
	}
	if welcome != nil {
		value, err := frame(*welcome, false)
		if err != nil {
			return nil, err
		}
		priorWelcome = &value
	}
	return json.Marshal(struct {
		Domain  string          `json:"domain"`
		Stage   envelope.Type   `json:"stage"`
		Message signatureFrame  `json:"message"`
		Hello   *signatureFrame `json:"hello"`
		Welcome *signatureFrame `json:"welcome"`
	}{"unimi.node-handshake.v1", message.Type, current, priorHello, priorWelcome})
}

func newMessage(kind envelope.Type, from, to string, reply ids.MessageID, body any) envelope.Message {
	data, _ := json.Marshal(body)
	return envelope.Message{Version: envelope.Version, Type: kind, ID: ids.NewMessage(), From: from, To: to, ReplyTo: reply, Body: data}
}

func retainMessage(message envelope.Message) envelope.Message {
	// JSON 解码器可复用 RawMessage 的底层内存；连接状态保留独立的历史签名字节。
	message.Body = slices.Clone(message.Body)
	return message
}
func invalidHandshake() error {
	return errs.New(errs.PermissionDenied, "handshake_invalid", "节点握手消息或顺序无效")
}
func validNonce(nonce string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(nonce)
	return err == nil && len(raw) == 32
}

func validateMessage(message envelope.Message, kind envelope.Type, from, to string, reply ids.MessageID) error {
	idKind, _, err := ids.Parse(string(message.ID))
	if err != nil || idKind != ids.KindMessage || message.Version != envelope.Version || message.Type != kind || message.From != from || message.To != to || from == to || message.ReplyTo != reply || len(message.Body) > envelope.MaxBodyBytes || message.Op != "" || message.Parent != "" || message.Principal != "" || !message.Deadline.IsZero() {
		return invalidHandshake()
	}
	return nil
}

func (m *Handshakes) verifyIdentity(ctx context.Context, node, public, contract string, features []string) error {
	pinned, err := m.trust.PublicKey(ctx, node)
	if err != nil {
		return err
	}
	if pinned != public {
		return errs.New(errs.PermissionDenied, "node_key_mismatch", "握手公钥与信任记录不匹配")
	}
	localMajor, _, _ := strings.Cut(m.contract, ".")
	remoteMajor, _, _ := strings.Cut(contract, ".")
	if contract == "" || localMajor != remoteMajor {
		return errs.New(errs.Precondition, "contract_mismatch", "节点契约主版本不兼容")
	}
	if features == nil || !slices.Equal(features, canonicalFeatures(features)) {
		return invalidHandshake()
	}
	return nil
}

func (m *Handshakes) session(node, public string, features []string, now int64) Session {
	local := m.featureSnapshot()
	intersection := []string{}
	for _, feature := range local {
		if slices.Contains(features, feature) {
			intersection = append(intersection, feature)
		}
	}
	return Session{Node: node, PublicKey: public, Contract: m.contract, Features: intersection, ClockSkew: time.UnixMilli(now).Sub(m.now())}
}

// Start 发起连接；目标公钥必须已经存在于信任表。
func (m *Handshakes) Start(ctx context.Context, to string) (*Handshake, envelope.Message, error) {
	if _, err := m.trust.PublicKey(ctx, to); err != nil {
		return nil, envelope.Message{}, err
	}
	nonce, err := randomToken()
	if err != nil {
		return nil, envelope.Message{}, err
	}
	features := m.featureSnapshot()
	body := envelope.HelloBody{Node: m.card.Node, Pubkey: m.card.PublicKey, Contract: m.contract, Features: features, Now: m.now().UnixMilli(), NonceB: nonce}
	message := newMessage(envelope.Hello, m.card.Node, to, "", body)
	data, err := signatureBytes(message, nil, nil)
	if err != nil {
		return nil, envelope.Message{}, err
	}
	body.Sig = sign(m.key, data)
	message.Body, _ = json.Marshal(body)
	return &Handshake{manager: m, hello: retainMessage(message), started: m.now(), stage: "hello_sent"}, message, nil
}

// AcceptHello 先验证固定公钥和签名，再占用随机数的重放记录。
func (m *Handshakes) AcceptHello(ctx context.Context, message envelope.Message) (*Handshake, envelope.Message, error) {
	if err := validateMessage(message, envelope.Hello, message.From, m.card.Node, ""); err != nil {
		return nil, envelope.Message{}, err
	}
	var body envelope.HelloBody
	if json.Unmarshal(message.Body, &body) != nil || body.Node != message.From || !validNonce(body.NonceB) {
		return nil, envelope.Message{}, invalidHandshake()
	}
	if err := m.verifyIdentity(ctx, body.Node, body.Pubkey, body.Contract, body.Features); err != nil {
		return nil, envelope.Message{}, err
	}
	data, err := signatureBytes(message, nil, nil)
	if err != nil {
		return nil, envelope.Message{}, err
	}
	if err := verify(body.Pubkey, data, body.Sig); err != nil {
		return nil, envelope.Message{}, err
	}
	m.mu.Lock()
	now := m.now()
	for key, expires := range m.seen {
		if !now.Before(expires) {
			delete(m.seen, key)
		}
	}
	replayKey := message.From + ":" + body.NonceB
	_, seen := m.seen[replayKey]
	if !seen {
		m.seen[replayKey] = now.Add(replayTTL)
	}
	m.mu.Unlock()
	if seen {
		return nil, envelope.Message{}, errs.New(errs.PermissionDenied, "handshake_replayed", "握手随机数已使用")
	}
	nonce, err := randomToken()
	if err != nil {
		return nil, envelope.Message{}, err
	}
	features := m.featureSnapshot()
	welcomeBody := envelope.WelcomeBody{Node: m.card.Node, Pubkey: m.card.PublicKey, Contract: m.contract, Features: features, Now: now.UnixMilli(), NonceA: nonce}
	welcome := newMessage(envelope.Welcome, m.card.Node, message.From, message.ID, welcomeBody)
	data, err = signatureBytes(welcome, &message, nil)
	if err != nil {
		return nil, envelope.Message{}, err
	}
	welcomeBody.SigOverNonceB = sign(m.key, data)
	welcome.Body, _ = json.Marshal(welcomeBody)
	h := &Handshake{manager: m, hello: retainMessage(message), welcome: retainMessage(welcome), started: now, stage: "welcome_sent", session: m.session(body.Node, body.Pubkey, body.Features, body.Now)}
	return h, welcome, nil
}

func (h *Handshake) enter(stage string) error {
	if h.stage != stage || h.manager.now().Sub(h.started) >= handshakeTTL {
		h.stage = "failed"
		return invalidHandshake()
	}
	h.stage = "failed"
	return nil
}

// AcceptWelcome 返回 Proof；调用方成功发送 Proof 后才可发送业务请求。
func (h *Handshake) AcceptWelcome(ctx context.Context, message envelope.Message) (envelope.Message, Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.enter("hello_sent"); err != nil {
		return envelope.Message{}, Session{}, err
	}
	m := h.manager
	if err := validateMessage(message, envelope.Welcome, h.hello.To, m.card.Node, h.hello.ID); err != nil {
		return envelope.Message{}, Session{}, err
	}
	var body envelope.WelcomeBody
	if json.Unmarshal(message.Body, &body) != nil || body.Node != message.From || !validNonce(body.NonceA) {
		return envelope.Message{}, Session{}, invalidHandshake()
	}
	if err := m.verifyIdentity(ctx, body.Node, body.Pubkey, body.Contract, body.Features); err != nil {
		return envelope.Message{}, Session{}, err
	}
	data, err := signatureBytes(message, &h.hello, nil)
	if err != nil {
		return envelope.Message{}, Session{}, err
	}
	if err := verify(body.Pubkey, data, body.SigOverNonceB); err != nil {
		return envelope.Message{}, Session{}, err
	}
	proof := newMessage(envelope.Proof, m.card.Node, message.From, message.ID, envelope.ProofBody{})
	data, err = signatureBytes(proof, &h.hello, &message)
	if err != nil {
		return envelope.Message{}, Session{}, err
	}
	proof.Body, _ = json.Marshal(envelope.ProofBody{SigOverNonceA: sign(m.key, data)})
	h.stage = "complete"
	return proof, m.session(body.Node, body.Pubkey, body.Features, body.Now), nil
}

// AcceptProof 是应答方允许业务请求前的最后一步，并再次检查撤销状态。
func (h *Handshake) AcceptProof(ctx context.Context, message envelope.Message) (Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.enter("welcome_sent"); err != nil {
		return Session{}, err
	}
	if err := validateMessage(message, envelope.Proof, h.hello.From, h.manager.card.Node, h.welcome.ID); err != nil {
		return Session{}, err
	}
	public, err := h.manager.trust.PublicKey(ctx, h.hello.From)
	if err != nil {
		return Session{}, err
	}
	if public != h.session.PublicKey {
		return Session{}, invalidHandshake()
	}
	var body envelope.ProofBody
	if json.Unmarshal(message.Body, &body) != nil {
		return Session{}, invalidHandshake()
	}
	data, err := signatureBytes(message, &h.hello, &h.welcome)
	if err != nil {
		return Session{}, err
	}
	if err := verify(public, data, body.SigOverNonceA); err != nil {
		return Session{}, err
	}
	h.stage = "complete"
	return h.session, nil
}
