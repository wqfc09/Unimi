// Package reviewer 定义 policy.reviewer@1 角色；此包不包含实现。
package reviewer

import (
	"context"
	"encoding/json"
)

// Role 是 Manifest 中的角色名称。
const Role = "policy.reviewer"

// Version 是角色主版本。
const Version = "1"

// Reviewer 对脱敏请求给出审查意见，Core 决定如何采用。
type Reviewer interface {
	// Info 返回审查者身份与层级。
	Info() ReviewerInfo
	// Review 产生审查意见；超时或错误由调用方当作无意见。
	Review(ctx context.Context, req ReviewRequest) (Verdict, error) // 超时或出错 = 无意见
}

// ReviewerInfo 描述审查层级与是否外发上下文。
type ReviewerInfo struct {
	Name     string `json:"name"`     // "agent-review" | "jev" | "openai-decisions" | …
	Tier     string `json:"tier"`     // "fast"：只给概率；"deep"：给四种判决之一
	External bool   `json:"external"` // 会把上下文发到 Unimi 与 Magpie 之外
}

// ReviewRequest 包含脱敏参数、上下文、轮次与允许的判决。
type ReviewRequest struct {
	Approval    string          `json:"approval"` // apr_
	Op          string          `json:"op"`       // 申请执行的操作，如 "git.push"
	Args        json.RawMessage `json:"args"`     // 原样参数（已脱敏）
	Risk        string          `json:"risk"`
	Requester   string          `json:"requester"`    // thr_ / ses_
	OnBehalfOf  string          `json:"on_behalf_of"` // prn_
	Workspace   string          `json:"workspace"`
	Reason      string          `json:"reason"`      // 申请理由
	Context     []ContextItem   `json:"context"`     // 改动摘要、最近回合摘要、目标信息；不含秘密
	Round       int             `json:"round"`       // 第几轮（need_info 补充后 +1）
	Supplements []string        `json:"supplements"` // 历次补充的内容
	Allowed     []string        `json:"allowed"`     // 本次在策略上最多可给出的判决（Core 按 mode 与 max_auto 计算）
}

// Verdict 是审查意见，核查项必须属于冻结清单。
type Verdict struct {
	Decision string             `json:"decision"` // "allow" | "allow_with_check" | "need_info" | "deny" | "escalate" | "abstain"
	Probs    map[string]float64 `json:"probs"`    // fast 层必填，如 {"safe":0.97,"risk":0.01,"needs_info":0.02}
	Missing  []string           `json:"missing"`  // need_info 时：要补充什么
	Checks   []string           `json:"checks"`   // allow_with_check 时：核查项 ID，只能取自固定清单
	Reason   string             `json:"reason"`
	Model    string             `json:"model"` // 实际使用的模型（能报告时）
}

// ContextItem 是已脱敏的审查上下文条目。
type ContextItem struct {
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Resource string `json:"resource,omitempty"`
}

const (
	CheckSnapshotFirst = "snapshot_first" // 先生成快照。
	CheckDryRun        = "dry_run"        // 先执行预演。
	CheckDiffWithin    = "diff_within"    // 变更须在授权范围内。
	CheckTestsPass     = "tests_pass"     // 相关测试须通过。
	CheckTargetMatches = "target_matches" // 目标须与批准内容一致。
)
