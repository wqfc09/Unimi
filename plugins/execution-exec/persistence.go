package exec

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
)

func (m *Module) outputPath(work string) (string, error) {
	kind, _, err := ids.Parse(work)
	if err != nil || kind != ids.KindWork {
		return "", errs.New(errs.InvalidInput, "invalid_work_id", "必须提供完整 Work ID")
	}
	return filepath.Join(m.state, work+".output"), nil
}

func resultState(err error) string {
	if err == nil {
		return host.ObservationSucceeded
	}
	switch errs.Normalize(err).Code {
	case errs.Cancelled:
		return host.ObservationCancelled
	case errs.UnknownOutcome:
		return host.ObservationUnknown
	default:
		return host.ObservationFailed
	}
}

// completedReceipt 核对执行完成回执，并单独报告保存输出的可用性，不推断旧进程状态。
func (m *Module) completedReceipt(record host.WorkRecord) (host.Observation, error) {
	if record.Plugin != "exec" || record.Name != "exec.run" || len(record.Attempts) != 1 {
		return host.Observation{}, errs.New(errs.UnknownOutcome, "exec_reconcile_unknown", "缺少完整且唯一的执行完成回执")
	}
	attempt := record.Attempts[0]
	if attempt.ID == "" || attempt.Kind != "exec.run" || attempt.Work != record.ID || attempt.EndedAt == nil || attempt.EndedAt.IsZero() || attempt.EndedAt.Before(record.CreatedAt) {
		return host.Observation{}, errs.New(errs.UnknownOutcome, "exec_reconcile_unknown", "缺少可核验的执行完成时间与归属")
	}
	var receipt struct {
		Op   ids.OpID `json:"op"`
		Data *struct {
			Work        string `json:"work"`
			OutputState string `json:"output_state"`
			ExitCode    *int   `json:"exit_code"`
			Cursor      *int64 `json:"cursor"`
			Truncated   *bool  `json:"truncated"`
		} `json:"data"`
		Err *errs.Error `json:"error"`
	}
	if err := json.Unmarshal(attempt.Result, &receipt); err != nil || receipt.Op != record.Op || receipt.Data == nil || receipt.Data.Work != string(record.ID) || receipt.Data.ExitCode == nil || receipt.Data.Cursor == nil || receipt.Data.Truncated == nil {
		return host.Observation{}, errs.New(errs.UnknownOutcome, "exec_reconcile_unknown", "执行结果回执缺少完整输出元数据")
	}
	output := RunOutput{Work: receipt.Data.Work, ExitCode: *receipt.Data.ExitCode, Cursor: *receipt.Data.Cursor, Truncated: *receipt.Data.Truncated}
	if output.Cursor < 0 || output.Cursor > maxOutput || (output.Truncated && output.Cursor != maxOutput) {
		return host.Observation{}, errs.New(errs.UnknownOutcome, "exec_reconcile_unknown", "执行输出回执的容量不合法")
	}
	state := host.ObservationSucceeded
	if receipt.Err != nil {
		state = resultState(receipt.Err)
	}
	if (attempt.State == "succeeded" && (receipt.Err != nil || output.ExitCode != 0)) || (attempt.State == "failed" && receipt.Err == nil) || (attempt.State != "succeeded" && attempt.State != "failed") || state == host.ObservationUnknown {
		return host.Observation{}, errs.New(errs.UnknownOutcome, "exec_reconcile_unknown", "执行尝试没有可确认的终态")
	}
	path, err := m.outputPath(string(record.ID))
	if err != nil {
		return host.Observation{}, errs.Wrap(err, errs.UnknownOutcome, "exec_reconcile_unknown", "执行结果缺少有效 Work ID")
	}

	output.OutputState = "available"
	if receipt.Data.OutputState == "unavailable" {
		output.OutputState = "unavailable"
	}
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		output.OutputState = "missing"
	case err != nil:
		output.OutputState = "unavailable"
	case !info.Mode().IsRegular() || info.Size() != output.Cursor:
		output.OutputState = "changed"
	}

	return host.Observation{Work: record.ID, State: state, Data: output, Err: receipt.Err, Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "attempt:" + string(attempt.ID), ObservedAt: *attempt.EndedAt}}, nil
}

func (m *Module) Reconcile(ctx context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	observations := make([]host.Observation, 0, len(open))
	for _, record := range open {
		if err := ctx.Err(); err != nil {
			return observations, err
		}
		observation, err := m.completedReceipt(record)
		if err != nil {
			failure := errs.Normalize(err)
			failure.SideEffect = errs.SideEffectPossible
			failure.Retryable = false
			observation = host.Observation{Work: record.ID, State: host.ObservationUnknown, Err: failure}
		}
		observations = append(observations, observation)
	}
	return observations, nil
}

func (m *Module) attach(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(AttachInput)
	path, err := m.outputPath(in.Work)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	s := m.sessions[in.Work]
	call := m.call
	m.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		file, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, errs.New(errs.NotFound, "exec_output_missing", "保存的执行输出文件缺失")
			}
			return nil, errs.Wrap(err, errs.Unavailable, "output_read_failed", "读取执行输出失败")
		}
		defer file.Close()
		state := s.state
		output, err := readOutput(file, in.Cursor, s.size, AttachOutput{OutputState: s.outputState, State: state, Done: state != "running" && state != host.ObservationUnknown, Truncated: s.truncated, TruncationKnown: true, RawAvailable: true})
		if err != nil {
			return nil, err
		}
		return m.presentOutput(ctx, in, output), nil
	}
	if call == nil {
		return nil, errs.New(errs.Unavailable, "work_status_unavailable", "历史输出读取需要已登记宿主的 work.status 能力")
	}
	request, _ := json.Marshal(struct {
		Work string `json:"work"`
	}{in.Work})
	result := call(ctx, op.Request{Name: "work.status", Args: request})
	if result.Err != nil {
		return nil, result.Err
	}
	raw, err := json.Marshal(result.Data)
	if err != nil {
		return nil, errs.Wrap(err, errs.Internal, "invalid_work_record", "宿主返回了无效的 Work 记录")
	}
	var record host.WorkRecord
	if err = json.Unmarshal(raw, &record); err != nil {
		return nil, errs.Wrap(err, errs.Internal, "invalid_work_record", "宿主返回了无效的 Work 记录")
	}
	if string(record.ID) != in.Work || record.Plugin != "exec" || record.Name != "exec.run" {
		return nil, errs.New(errs.Precondition, "not_exec_work", "该 Work 不属于 exec.run")
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errs.New(errs.NotFound, "exec_output_missing", "保存的执行输出文件缺失")
		}
		return nil, errs.Wrap(err, errs.Unavailable, "output_read_failed", "读取历史执行输出失败")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "output_read_failed", "读取历史执行输出失败")
	}
	if !info.Mode().IsRegular() || info.Size() > maxOutput {
		return nil, errs.New(errs.Precondition, "invalid_output_file", "历史输出文件类型或容量不合法")
	}
	flags := AttachOutput{OutputState: "available", State: host.ObservationUnknown, Historical: true}
	observation, receiptErr := m.completedReceipt(record)
	if receiptErr == nil {
		output := observation.Data.(RunOutput)
		flags.OutputState = output.OutputState
		flags.Truncated = output.Truncated
		flags.TruncationKnown = true
		if record.EndedAt != nil && (record.State == host.ObservationSucceeded || record.State == host.ObservationFailed || record.State == host.ObservationCancelled) {
			flags.State = record.State
			flags.Done = true
		}
	}
	output, err := readOutput(file, in.Cursor, info.Size(), flags)
	if err != nil {
		return nil, err
	}
	return m.presentOutput(ctx, in, output), nil
}

func (m *Module) presentOutput(ctx context.Context, in AttachInput, output AttachOutput) AttachOutput {
	if in.Raw || output.Historical || output.Data == "" {
		output.RawAvailable = true
		return output
	}
	key := in.Work + ":" + strconv.FormatInt(in.Cursor, 10)
	m.mu.Lock()
	if cached, ok := m.cache[key]; ok {
		m.mu.Unlock()
		return cached.value
	}
	m.mu.Unlock()
	filtered, ok := filterWithRTK(ctx, []byte(output.Data))
	if !ok {
		output.RawAvailable = true
		return output
	}
	output.Data = string(filtered)
	output.Filtered = true
	output.RawAvailable = true
	output.Notice = "结果经过 rtk 精简，可设置 raw=true 查看原始结果"
	m.mu.Lock()
	if _, exists := m.cache[key]; !exists {
		if len(m.cacheOrder) >= 10 {
			old := m.cacheOrder[0]
			m.cacheOrder = m.cacheOrder[1:]
			delete(m.cache, old)
		}
		m.cacheOrder = append(m.cacheOrder, key)
	}
	m.cache[key] = cachedOutput{key: key, value: output}
	m.mu.Unlock()
	return output
}

func readOutput(file *os.File, cursor, size int64, flags AttachOutput) (AttachOutput, error) {
	if cursor < 0 || cursor > size {
		return AttachOutput{}, errs.New(errs.InvalidInput, "invalid_cursor", "输出游标超出已有内容")
	}
	count := min(int64(pageSize), size-cursor)
	data := make([]byte, count)
	n, err := file.ReadAt(data, cursor)
	if err != nil && err != io.EOF {
		return AttachOutput{}, errs.Wrap(err, errs.Unavailable, "output_read_failed", "读取执行输出失败")
	}
	if int64(n) != count {
		return AttachOutput{}, errs.New(errs.Unavailable, "output_changed", "执行输出在读取过程中改变，请重新查询")
	}
	if len(data) > 0 && (!flags.Done || count < size-cursor) {
		start := len(data) - 1
		for start > 0 && !utf8.RuneStart(data[start]) {
			start--
		}
		if !utf8.FullRune(data[start:]) {
			data = data[:start]
			count = int64(start)
		}
	}
	flags.Data = string(data)
	flags.Cursor = cursor + count
	return flags, nil
}
