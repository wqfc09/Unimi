// Package work 持久化长任务、外部副作用尝试、幂等结果与资源租约。
package work

import "github.com/wqfc09/unimi/core/contract/errs"

// State 是数据库中的长任务状态；Unknown 保持未终结，等待真实证据。
type State string

const (
	Accepted        State = "accepted"
	Preparing       State = "preparing"
	WaitingApproval State = "waiting_approval"
	Running         State = "running"
	CancelRequested State = "cancel_requested"
	Succeeded       State = "succeeded"
	Failed          State = "failed"
	Cancelled       State = "cancelled"
	Unknown         State = "unknown"
)

var transitions = map[State][]State{
	Accepted:        {Preparing, Running, CancelRequested, Failed, Unknown},
	Preparing:       {WaitingApproval, Running, CancelRequested, Failed, Unknown},
	WaitingApproval: {Preparing, Running, CancelRequested, Failed, Unknown},
	Running:         {WaitingApproval, CancelRequested, Succeeded, Failed, Unknown},
	CancelRequested: {Succeeded, Failed, Cancelled, Unknown},
	Unknown:         {Preparing, Running, Succeeded, Failed, Cancelled},
}

// Transition 检查状态转换；非法转换属于实现错误，返回 internal。
func Transition(from, to State) error {
	for _, allowed := range transitions[from] {
		if allowed == to {
			return nil
		}
	}
	return errs.New(errs.Internal, "invalid_work_transition", "非法的长任务状态转换").With("from", from).With("to", to)
}

func terminal(state State) bool { return state == Succeeded || state == Failed || state == Cancelled }
