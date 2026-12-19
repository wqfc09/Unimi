// Package ids 生成完整 ULID 标识并在边界解析冻结的 ID 格式。
package ids

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/oklog/ulid/v2"
	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
)

// Kind 是标识的对象类别。
type Kind string

const (
	KindNode         Kind = "node"          // node_ 标识。
	KindOp           Kind = "op"            // op_ 标识。
	KindWork         Kind = "work"          // w_ 标识。
	KindEvent        Kind = "event"         // ev_ 标识。
	KindMessage      Kind = "message"       // m_ 标识。
	KindWorkspace    Kind = "workspace"     // ws_ 标识。
	KindPrincipal    Kind = "principal"     // prn_ 标识。
	KindClient       Kind = "client"        // cli_ 标识。
	KindSession      Kind = "session"       // ses_ 标识。
	KindApproval     Kind = "approval"      // apr_ 标识。
	KindReview       Kind = "review"        // rev_ 标识。
	KindAgent        Kind = "agent"         // agt_ 标识。
	KindThread       Kind = "thread"        // thr_ 标识。
	KindTurn         Kind = "turn"          // trn_ 标识。
	KindPlan         Kind = "plan"          // pl_ 标识。
	KindNote         Kind = "note"          // n_ 标识。
	KindLease        Kind = "lease"         // ls_ 标识。
	KindSessionPack  Kind = "session_pack"  // spk_ 标识。
	KindInboxMessage Kind = "inbox_message" // msg_ 标识。
	KindPasskey      Kind = "passkey"       // pk_ 标识。
	KindCandidate    Kind = "candidate"     // cand_ 标识。
	KindAttempt      Kind = "attempt"       // att_ 标识。
	KindSnapshot     Kind = "snapshot"      // 正式或临时快照编号。
	KindAddress      Kind = "address"       // Unimi 逻辑地址。
	KindExternal     Kind = "external"      // 外部命名空间标识。
)

// NodeID 是 node 对象的完整标识。
type NodeID string

// OpID 是 op 对象的完整标识。
type OpID = base.OpID

// NewOp 生成带 op_ 前缀的完整 ULID。
func NewOp() OpID { return OpID("op_" + ulid.Make().String()) }

// WorkID 是 work 对象的完整标识。
type WorkID = base.WorkID

// NewWork 生成带 w_ 前缀的完整 ULID。
func NewWork() WorkID { return WorkID("w_" + ulid.Make().String()) }

// EventID 是 event 对象的完整标识。
type EventID = base.EventID

// NewEvent 生成带 ev_ 前缀的完整 ULID。
func NewEvent() EventID { return EventID("ev_" + ulid.Make().String()) }

// MessageID 是 message 对象的完整标识。
type MessageID string

// NewMessage 生成带 m_ 前缀的完整 ULID。
func NewMessage() MessageID { return MessageID("m_" + ulid.Make().String()) }

// WorkspaceID 是 workspace 对象的完整标识。
type WorkspaceID string

// PrincipalID 是 principal 对象的完整标识。
type PrincipalID string

// NewPrincipal 生成带 prn_ 前缀的完整 ULID。
func NewPrincipal() PrincipalID { return PrincipalID("prn_" + ulid.Make().String()) }

// ClientID 是 client 对象的完整标识。
type ClientID string

// NewClient 生成带 cli_ 前缀的完整 ULID。
func NewClient() ClientID { return ClientID("cli_" + ulid.Make().String()) }

// SessionID 是 session 对象的完整标识。
type SessionID string

// NewSession 生成带 ses_ 前缀的完整 ULID。
func NewSession() SessionID { return SessionID("ses_" + ulid.Make().String()) }

// ApprovalID 是 approval 对象的完整标识。
type ApprovalID string

// NewApproval 生成带 apr_ 前缀的完整 ULID。
func NewApproval() ApprovalID { return ApprovalID("apr_" + ulid.Make().String()) }

// ReviewID 是 review 对象的完整标识。
type ReviewID string

// NewReview 生成带 rev_ 前缀的完整 ULID。
func NewReview() ReviewID { return ReviewID("rev_" + ulid.Make().String()) }

// AgentID 是 agent 对象的完整标识。
type AgentID string

// ThreadID 是 thread 对象的完整标识。
type ThreadID string

// NewThread 生成带 thr_ 前缀的完整 ULID。
func NewThread() ThreadID { return ThreadID("thr_" + ulid.Make().String()) }

// TurnID 是 turn 对象的完整标识。
type TurnID string

// NewTurn 生成带 trn_ 前缀的完整 ULID。
func NewTurn() TurnID { return TurnID("trn_" + ulid.Make().String()) }

// PlanID 是 plan 对象的完整标识。
type PlanID string

// NewPlan 生成带 pl_ 前缀的完整 ULID。
func NewPlan() PlanID { return PlanID("pl_" + ulid.Make().String()) }

// NoteID 是 note 对象的完整标识。
type NoteID string

// NewNote 生成带 n_ 前缀的完整 ULID。
func NewNote() NoteID { return NoteID("n_" + ulid.Make().String()) }

// LeaseID 是 lease 对象的完整标识。
type LeaseID string

// NewLease 生成带 ls_ 前缀的完整 ULID。
func NewLease() LeaseID { return LeaseID("ls_" + ulid.Make().String()) }

// SessionPackID 是 session_pack 对象的完整标识。
type SessionPackID string

// NewSessionPack 生成带 spk_ 前缀的完整 ULID。
func NewSessionPack() SessionPackID { return SessionPackID("spk_" + ulid.Make().String()) }

// InboxMessageID 是 inbox_message 对象的完整标识。
type InboxMessageID string

// NewInboxMessage 生成带 msg_ 前缀的完整 ULID。
func NewInboxMessage() InboxMessageID { return InboxMessageID("msg_" + ulid.Make().String()) }

// PasskeyID 是 passkey 对象的完整标识。
type PasskeyID string

// NewPasskey 生成带 pk_ 前缀的完整 ULID。
func NewPasskey() PasskeyID { return PasskeyID("pk_" + ulid.Make().String()) }

// CandidateID 是 candidate 对象的完整标识。
type CandidateID string

// NewCandidate 生成带 cand_ 前缀的完整 ULID。
func NewCandidate() CandidateID { return CandidateID("cand_" + ulid.Make().String()) }

// AttemptID 是 attempt 对象的完整标识。
type AttemptID = base.AttemptID

// NewAttempt 生成带 att_ 前缀的完整 ULID。
func NewAttempt() AttemptID { return AttemptID("att_" + ulid.Make().String()) }

var named = regexp.MustCompile(`^[a-z0-9_]+$`)
var formalSnapshot = regexp.MustCompile(`^S-[0-9]{4,}$`)
var temporarySnapshot = regexp.MustCompile(`^S-[A-Za-z][A-Za-z0-9-]*-[0-9]{4,}\+T[1-9][0-9]*$`)
var pathName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)
var namespace = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Parse 返回类别与去掉前缀的内容；格式错误或未知前缀返回 invalid_input。
func Parse(s string) (Kind, string, error) {
	invalid := func() (Kind, string, error) {
		return "", "", errs.New(errs.InvalidInput, "invalid_id", fmt.Sprintf("无效 ID：%q", s))
	}
	if strings.HasPrefix(s, "unimi://") {
		u, e := url.Parse(s)
		if e != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !pathName.MatchString(u.Host) {
			return invalid()
		}
		workspace, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		if !pathName.MatchString(workspace) {
			return invalid()
		}
		return KindAddress, s, nil
	}
	if strings.HasPrefix(s, "S-") {
		if formalSnapshot.MatchString(s) || temporarySnapshot.MatchString(s) {
			return KindSnapshot, strings.TrimPrefix(s, "S-"), nil
		}
		return invalid()
	}
	if ns, value, ok := strings.Cut(s, ":"); ok {
		if namespace.MatchString(ns) && value != "" {
			return KindExternal, s, nil
		}
		return invalid()
	}

	prefix, value, ok := strings.Cut(s, "_")
	if !ok {
		return invalid()
	}
	spec, ok := prefixes[prefix+"_"]
	if !ok {
		return invalid()
	}
	if spec.named {
		if !named.MatchString(value) {
			return invalid()
		}
	} else if _, err := ulid.ParseStrict(value); err != nil {
		return invalid()
	}
	return spec.kind, value, nil
}

var prefixes = map[string]struct {
	kind  Kind
	named bool
}{
	"node_": {KindNode, true},
	"op_":   {KindOp, false},
	"w_":    {KindWork, false},
	"ev_":   {KindEvent, false},
	"m_":    {KindMessage, false},
	"ws_":   {KindWorkspace, true},
	"prn_":  {KindPrincipal, false},
	"cli_":  {KindClient, false},
	"ses_":  {KindSession, false},
	"apr_":  {KindApproval, false},
	"rev_":  {KindReview, false},
	"agt_":  {KindAgent, true},
	"thr_":  {KindThread, false},
	"trn_":  {KindTurn, false},
	"pl_":   {KindPlan, false},
	"n_":    {KindNote, false},
	"ls_":   {KindLease, false},
	"spk_":  {KindSessionPack, false},
	"msg_":  {KindInboxMessage, false},
	"pk_":   {KindPasskey, false},
	"cand_": {KindCandidate, false},
	"att_":  {KindAttempt, false},
}
