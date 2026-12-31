package work

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

type MirrorReceipt struct {
	Ordinal      int    `json:"ordinal"`
	ResultDigest string `json:"result_digest"`
}

// MirrorSnapshot 只用于同步显示。续跑仍须在原节点重新授权、核对计划和认领版本。
type MirrorSnapshot struct {
	Work        ids.WorkID      `json:"work"`
	Version     int64           `json:"version"`
	State       string          `json:"state"`
	PlanDigest  string          `json:"plan_digest"`
	Steps       int             `json:"steps"` // 计划清理后若没有进度记录，0 表示未知。
	Completed   []MirrorReceipt `json:"completed"`
	Uncertain   bool            `json:"uncertain"`
	LastAttempt host.AttemptID  `json:"-"`
	LastOrdinal int             `json:"-"`
	LastKind    string          `json:"-"`
}

// Mirror 由入口传入已授权的原主体和绑定引用。意图和回执可在同一版本内变化，每次都在同一事务内重读。
func (m *Manager) Mirror(ctx context.Context, id ids.WorkID, principal, bindingRef string, configVersion int64) (MirrorSnapshot, error) {
	var out MirrorSnapshot
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		r, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		digest, ok := strings.CutPrefix(r.ProviderRef, r.Plugin+":"+bindingRef+":")
		if !ok || principal == "" || bindingRef == "" || principal != r.Principal || r.ConfigVersion != configVersion || len(digest) != sha256.Size*2 || strings.Trim(digest, "0123456789abcdef") != "" {
			return errs.New(errs.PermissionDenied, "work_binding_required", "请使用本人原任务与已启用的绑定")
		}
		out = MirrorSnapshot{Work: id, Version: r.Version, State: r.State, PlanDigest: digest, Completed: []MirrorReceipt{}}
		invalid := errs.New(errs.Precondition, "work_checkpoint_invalid", "计划或步骤回执与原任务不符")
		var plan []byte
		err = tx.QueryRowContext(ctx, "SELECT plan FROM work_plan WHERE work=?", id).Scan(&plan)
		switch {
		case err == sql.ErrNoRows && (terminal(State(r.State)) || State(r.State) == CancelRequested):
			if r.Progress != nil {
				out.Steps = int(r.Progress.Total)
			}
		case err == sql.ErrNoRows:
			return invalid
		case err != nil:
			return err
		default:
			sum := sha256.Sum256(plan)
			var p struct {
				Steps   []json.RawMessage `json:"steps"`
				Command string            `json:"command"`
			}
			if hex.EncodeToString(sum[:]) != digest || json.Unmarshal(plan, &p) != nil {
				return invalid
			}
			out.Steps = len(p.Steps)
			if len(p.Steps) == 0 && p.Command != "" {
				out.Steps = 1
			}
			if out.Steps == 0 {
				return invalid
			}
		}
		history, err := attempts(ctx, tx, id)
		if err != nil {
			return err
		}
		if out.Steps != 0 && len(history) > out.Steps {
			return invalid
		}
		for i, a := range history {
			out.LastAttempt, out.LastKind, out.LastOrdinal = a.ID, a.Kind, a.Ordinal
			var intent struct {
				Index *int `json:"index"`
			}
			if a.Ordinal != i+1 || json.Unmarshal(a.Intent, &intent) != nil || intent.Index == nil || *intent.Index != i {
				return invalid
			}
			if a.State != "succeeded" {
				if i != len(history)-1 {
					return invalid
				}
				out.Uncertain = a.State != "failed" || a.EndedAt == nil
				break
			}
			var receipt struct {
				Op    ids.OpID
				Error json.RawMessage
				Data  *struct {
					Op    ids.OpID
					Error json.RawMessage
				}
			}
			if a.EndedAt == nil || json.Unmarshal(a.Result, &receipt) != nil || receipt.Op != r.Op || receipt.Error != nil || receipt.Data == nil || receipt.Data.Op == "" || receipt.Data.Error != nil {
				return invalid
			}
			out.Completed = append(out.Completed, MirrorReceipt{Ordinal: a.Ordinal, ResultDigest: fmt.Sprintf("%x", sha256.Sum256(a.Result))})
		}
		return nil
	})
	if err != nil {
		return MirrorSnapshot{}, err
	}
	return out, nil
}
