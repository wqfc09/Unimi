package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

// reconcileCompletions 只核对宿主给出的 complete 意图与本插件的持久收尾回执。
func (m *Module) reconcileCompletions(ctx context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	out := []host.Observation{}
	for _, work := range open {
		if work.Name != "agent.thread.complete" {
			continue
		}
		observation := host.Observation{Work: work.ID, State: host.ObservationUnknown}
		var thread, workspace string
		for _, attempt := range work.Attempts {
			if attempt.Kind != "agent.complete" || attempt.Work != work.ID {
				continue
			}
			var intent struct {
				Thread    string `json:"thread"`
				Workspace string `json:"workspace"`
			}
			if err := json.Unmarshal(attempt.Intent, &intent); err != nil {
				return nil, storage(err)
			}
			if thread != "" && (thread != intent.Thread || workspace != intent.Workspace) {
				return nil, errs.New(errs.Precondition, "completion_work_ambiguous", "同一任务记录了不同线程的收尾意图")
			}
			thread, workspace = intent.Thread, intent.Workspace
		}
		if thread == "" {
			out = append(out, observation)
			continue
		}
		binding, state, completed, err := m.completionBinding(ctx, thread)
		if err != nil {
			return nil, err
		}
		if binding.Workspace != workspace || (work.Workspace != "" && work.Workspace != workspace) {
			return nil, errs.New(errs.PermissionDenied, "completion_workspace_mismatch", "收尾任务与原线程Workspace不匹配")
		}
		if _, err := m.workspace(ctx, binding.Workspace); err != nil {
			return nil, err
		}
		observation.Data = map[string]string{"thread": thread}
		if state == "ended" && completed.Valid {
			var note string
			var cleaned int64
			if err := m.store.DB().QueryRowContext(ctx, `SELECT note,cleaned_at FROM p_agent_completion WHERE thread=? AND cleaned_at IS NOT NULL AND note IS NOT NULL`, thread).Scan(&note, &cleaned); err != nil {
				// An ended thread with a completion timestamp is not enough to
				// declare success.  The handoff note and cleanup receipt are the
				// durable evidence that the completion boundary actually ran.
				if errors.Is(err, sql.ErrNoRows) {
					observation.Err = errs.New(errs.UnknownOutcome, "completion_record_incomplete", "线程已标记结束，但完整收尾回执尚未确认")
					out = append(out, observation)
					continue
				}
				return nil, recordError(err, "completion")
			}
			if note != "" && cleaned == completed.Int64 {
				observation.State = host.ObservationSucceeded
				observation.Data = CompleteOutput{Thread: thread, State: state, Note: note, CompletedAt: completed.Int64}
				observation.Evidence = &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "agent-completion:" + thread, ObservedAt: time.Now().UTC()}
			} else {
				observation.Err = errs.New(errs.UnknownOutcome, "completion_record_incomplete", "线程已标记结束，但收尾交接或清理时间戳不匹配")
			}
		} else {
			observation.Err = errs.New(errs.UnknownOutcome, "agent_cleanup_pending", "收尾释放尚未全部确认，禁止恢复执行")
		}
		out = append(out, observation)
	}
	return out, nil
}
