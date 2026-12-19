package collab

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

type PlanGetInput struct {
	Plan string `json:"plan"`
}

// PlanUpdateInput 用完整步骤列表替换计划；创建时省略 Plan 并指定版本零。
type PlanUpdateInput struct {
	Plan            string     `json:"plan,omitempty"`
	Workspace       string     `json:"workspace"`
	Session         string     `json:"session"`
	Goal            string     `json:"goal"`
	State           string     `json:"state" enum:"active,done,abandoned"`
	ExpectedVersion int64      `json:"expected_version" min:"0"`
	Steps           []PlanStep `json:"steps"`
}

type PlanStep struct {
	Ordinal   int     `json:"ordinal"`
	Title     string  `json:"title"`
	State     string  `json:"state"`
	ClaimedBy *string `json:"claimed_by,omitempty"`
	Lease     *string `json:"lease,omitempty"`
	Evidence  *string `json:"evidence,omitempty"`
}

type Plan struct {
	ID              string     `json:"id"`
	Workspace       string     `json:"workspace"`
	Session         string     `json:"session"`
	Goal            string     `json:"goal"`
	State           string     `json:"state"`
	PendingDelivery bool       `json:"pending_delivery"`
	Version         int64      `json:"version"`
	CreatedAt       int64      `json:"created_at"`
	UpdatedAt       int64      `json:"updated_at"`
	Steps           []PlanStep `json:"steps"`
}

type PlanOutput struct {
	Plan Plan `json:"plan"`
}

func (m *Module) planGet(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	_, err := m.principal(ctx)
	if err != nil {
		return nil, err
	}
	in := args.(PlanGetInput)
	if err := requireID(in.Plan, ids.KindPlan); err != nil {
		return nil, err
	}
	p, err := m.loadPlan(ctx, in.Plan)
	if err != nil {
		return nil, err
	}
	if err := m.sessionAccess(ctx, p.Session, p.Workspace, false); err != nil {
		return nil, err
	}
	return PlanOutput{Plan: p}, nil
}

func (m *Module) planUpdate(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	principal, err := m.principal(ctx)
	if err != nil {
		return nil, err
	}
	in := args.(PlanUpdateInput)
	if err := requireID(in.Workspace, ids.KindWorkspace); err != nil {
		return nil, err
	}
	if err := m.sessionAccess(ctx, in.Session, in.Workspace, true); err != nil {
		return nil, err
	}
	if in.ExpectedVersion < 0 || (in.Plan == "" && in.ExpectedVersion != 0) || (in.Plan != "" && in.ExpectedVersion == 0) {
		return nil, errs.New(errs.InvalidInput, "invalid_plan_version", "创建计划使用版本零；更新必须给出已有版本")
	}
	if in.Plan != "" {
		if err := requireID(in.Plan, ids.KindPlan); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(in.Goal) == "" || (in.State != "active" && in.State != "done" && in.State != "abandoned") {
		return nil, errs.New(errs.InvalidInput, "invalid_plan", "计划需要非空目标与 active、done 或 abandoned 状态")
	}
	if err := m.validateSteps(ctx, principal, in); err != nil {
		return nil, err
	}
	now := time.Now().UTC().UnixMilli()
	p := Plan{ID: in.Plan, Workspace: in.Workspace, Session: in.Session, Goal: in.Goal, State: in.State, Version: in.ExpectedVersion + 1, CreatedAt: now, UpdatedAt: now, Steps: in.Steps}
	if p.Steps == nil {
		p.Steps = []PlanStep{}
	}
	if p.ID == "" {
		p.ID = string(ids.NewPlan())
	}
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		if in.Plan == "" {
			_, err := tx.ExecContext(ctx, `INSERT INTO p_collab_plan(id,workspace,session,goal,state,version,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, p.ID, p.Workspace, p.Session, p.Goal, p.State, p.Version, now, now)
			if err != nil {
				return storageError(err)
			}
		} else {
			var workspace, session string
			var version int64
			if err := tx.QueryRowContext(ctx, `SELECT workspace,session,version,created_at FROM p_collab_plan WHERE id=?`, p.ID).Scan(&workspace, &session, &version, &p.CreatedAt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return errs.New(errs.NotFound, "plan_not_found", "计划不存在")
				}
				return storageError(err)
			}
			if workspace != p.Workspace || session != p.Session {
				return errs.New(errs.Precondition, "plan_binding_immutable", "计划所属 Workspace 与 Session 不可修改")
			}
			if version != in.ExpectedVersion {
				return errs.New(errs.Conflict, "plan_version_conflict", "计划已更新，请读取当前版本后再修改").With("version", version)
			}
			result, err := tx.ExecContext(ctx, `UPDATE p_collab_plan SET goal=?,state=?,version=version+1,updated_at=? WHERE id=? AND version=?`, p.Goal, p.State, now, p.ID, in.ExpectedVersion)
			if err != nil {
				return storageError(err)
			}
			if affected, err := result.RowsAffected(); err != nil || affected != 1 {
				return errs.New(errs.Conflict, "plan_version_conflict", "计划版本冲突")
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM p_collab_step WHERE plan=?`, p.ID); err != nil {
				return storageError(err)
			}
		}
		for _, step := range p.Steps {
			if _, err := tx.ExecContext(ctx, `INSERT INTO p_collab_step(plan,ordinal,title,state,claimed_by,lease,evidence) VALUES(?,?,?,?,?,?,?)`, p.ID, step.Ordinal, step.Title, step.State, step.ClaimedBy, step.Lease, step.Evidence); err != nil {
				return storageError(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return PlanOutput{Plan: p}, nil
}

func (m *Module) validateSteps(ctx context.Context, principal string, in PlanUpdateInput) error {
	seen := make(map[int]bool, len(in.Steps))
	if in.State == "done" && len(in.Steps) == 0 {
		return errs.New(errs.Precondition, "evidence_required", "完成计划需要已完成或跳过的明确步骤")
	}
	for _, step := range in.Steps {
		if step.Ordinal < 1 || seen[step.Ordinal] || strings.TrimSpace(step.Title) == "" {
			return errs.New(errs.InvalidInput, "invalid_plan_step", "步骤需要唯一正整数序号与非空标题")
		}
		seen[step.Ordinal] = true
		if step.State == "claimed" || step.ClaimedBy != nil || step.Lease != nil {
			return errs.New(errs.Precondition, "step_claim_unavailable", "步骤认领需要可信 Agent 与真实租约，当前入口尚未支持")
		}
		switch step.State {
		case "todo", "claimed_done", "skipped":
			if step.Evidence != nil {
				return errs.New(errs.InvalidInput, "unexpected_step_evidence", "仅 done 步骤携带完成证据")
			}
		case "done":
			if step.Evidence == nil || *step.Evidence == "" {
				return errs.New(errs.Precondition, "evidence_required", "done 步骤必须引用已核实成功的 Work")
			}
			kind, _, err := ids.Parse(*step.Evidence)
			if err != nil || kind != ids.KindWork {
				return errs.New(errs.Precondition, "evidence_required", "当前只接受可核验 Work；人的确认入口尚未实现")
			}
			record, err := m.workFact(ctx, principal, *step.Evidence)
			if err != nil {
				return err
			}
			if record.State != host.ObservationSucceeded || record.Workspace != in.Workspace {
				return errs.New(errs.Precondition, "evidence_required", "证据 Work 必须属于同一 Workspace 且实际状态为 succeeded")
			}
		default:
			return errs.New(errs.InvalidInput, "invalid_step_state", "步骤状态无效")
		}
		if in.State == "done" && step.State != "done" && step.State != "skipped" {
			return errs.New(errs.Precondition, "plan_steps_incomplete", "计划完成前所有步骤须 done 或 skipped；claimed_done 仍未核实")
		}
	}
	return nil
}

func (m *Module) loadPlan(ctx context.Context, id string) (Plan, error) {
	var p Plan
	err := m.store.Tx(ctx, func(tx host.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id,workspace,session,goal,state,pending_delivery,version,created_at,updated_at FROM p_collab_plan WHERE id=?`, id).Scan(&p.ID, &p.Workspace, &p.Session, &p.Goal, &p.State, &p.PendingDelivery, &p.Version, &p.CreatedAt, &p.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return errs.New(errs.NotFound, "plan_not_found", "计划不存在")
		}
		if err != nil {
			return storageError(err)
		}
		rows, err := tx.QueryContext(ctx, `SELECT ordinal,title,state,claimed_by,lease,evidence FROM p_collab_step WHERE plan=? ORDER BY ordinal`, id)
		if err != nil {
			return storageError(err)
		}
		defer rows.Close()
		p.Steps = []PlanStep{}
		for rows.Next() {
			var step PlanStep
			if err := rows.Scan(&step.Ordinal, &step.Title, &step.State, &step.ClaimedBy, &step.Lease, &step.Evidence); err != nil {
				return storageError(err)
			}
			p.Steps = append(p.Steps, step)
		}
		if err := rows.Err(); err != nil {
			return storageError(err)
		}
		return nil
	})
	return p, err
}
