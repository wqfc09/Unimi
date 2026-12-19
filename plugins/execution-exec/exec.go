// Package exec 提供阶段 B 的本机人类 CLI 执行能力；工作目录约束不构成沙箱。
package exec

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/logging"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
)

const maxOutput = 8 << 20
const pageSize = 64 << 10

// RunInput 仅支持本机已有目录；script 固定通过 /bin/sh -c 执行。
type RunInput struct {
	Node      string            `json:"node,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Script    string            `json:"script,omitempty"`
	View      string            `json:"view,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int64             `json:"timeout_ms,omitempty" min:"0" max:"86400000"`
	PTY       bool              `json:"pty,omitempty"`
}

type InputInput struct {
	Work string `json:"work"`
	Data string `json:"data"`
	EOF  bool   `json:"eof,omitempty"`
}
type AttachInput struct {
	Work   string `json:"work"`
	Cursor int64  `json:"cursor,omitempty" min:"0"`
	Raw    bool   `json:"raw,omitempty"`
}
type RunOutput struct {
	OutputState string `json:"output_state"`
	Work        string `json:"work"`
	ExitCode    int    `json:"exit_code"`
	Cursor      int64  `json:"cursor"`
	Truncated   bool   `json:"truncated"`
}
type AttachOutput struct {
	OutputState     string `json:"output_state"`
	Data            string `json:"data"`
	Cursor          int64  `json:"cursor"`
	Done            bool   `json:"done"`
	Truncated       bool   `json:"truncated"`
	State           string `json:"state"`
	Historical      bool   `json:"historical"`
	TruncationKnown bool   `json:"truncation_known"`
	Filtered        bool   `json:"filtered"`
	RawAvailable    bool   `json:"raw_available"`
	Notice          string `json:"notice,omitempty"`
}
type InputOutput struct {
	Written int `json:"written"`
}

// Module 保存本次进程的运行会话；持久输出和 Core 尝试回执用于重启核对。
type Module struct {
	root, state string
	mu          sync.Mutex
	sessions    map[string]*session
	stop        chan struct{}
	closed      bool
	call        func(context.Context, op.Request) op.Result
	cache       map[string]cachedOutput
	cacheOrder  []string
}

type cachedOutput struct {
	key   string
	value AttachOutput
}

type session struct {
	mu          sync.Mutex
	output      *os.File
	input       *os.File
	size        int64
	truncated   bool
	done        chan struct{}
	stopErr     error
	state       string
	outputState string
}

// New 由宿主明确传入工作目录根及持久状态目录；输出不会在 Close 时删除。
func New(root, stateDir string) (*Module, error) {
	if root == "" {
		return nil, errs.New(errs.InvalidInput, "root_required", "宿主必须明确提供执行根")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errs.New(errs.InvalidInput, "root_not_directory", "执行根必须是已有目录")
	}

	if stateDir == "" {
		return nil, errs.New(errs.InvalidInput, "state_required", "宿主必须明确提供执行状态目录")
	}
	state, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{state, filepath.Join(state, "home")} {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if err = os.Chmod(dir, 0700); err != nil {
			return nil, err
		}
	}
	state, err = filepath.EvalSymlinks(state)
	if err != nil {
		return nil, err
	}

	return &Module{root: absolute, state: state, sessions: map[string]*session{}, cache: map[string]cachedOutput{}, stop: make(chan struct{})}, nil
}

func (*Module) Manifest() manifest.Manifest {
	return manifest.Manifest{ID: "exec", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryUtility, Tier: manifest.TierL3, Operations: []string{"exec.run", "exec.input", "exec.attach"}, Platforms: []string{"darwin", "linux"}}
}
func (m *Module) Provision(_ context.Context, h host.Host) error {
	for _, d := range m.Definitions() {
		if err := h.RegisterOp(d); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.call = h.Call
	m.mu.Unlock()
	return nil
}
func (m *Module) Definitions() []op.Def {
	return []op.Def{
		{Name: "exec.run", Summary: "本机 CLI 执行命令（无沙箱）", Risk: op.RiskExec, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisAlways, Input: RunInput{}, Output: RunOutput{}, Handler: m.run},
		{Name: "exec.input", Summary: "输入运行中的命令", Risk: op.RiskExec, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: InputInput{}, Output: InputOutput{}, Handler: m.input},
		{Name: "exec.attach", Summary: "按字节游标读取合并输出", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: AttachInput{}, Output: AttachOutput{}, Handler: m.attach},
	}
}
func (*Module) Capabilities() []host.Capability {
	if !platformSupported {
		return []host.Capability{{Name: "exec.local_cli", Ready: false, Reason: "unsupported_platform"}}
	}
	return []host.Capability{{Name: "exec.local_cli", Ready: true}}
}
func (m *Module) Close(ctx context.Context) error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.stop)
	}
	sessions := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		select {
		case <-s.done:
		case <-ctx.Done():
			return errs.New(errs.Timeout, "exec_close_timeout", "等待执行进程停止超时")
		}
	}
	for _, s := range sessions {
		s.mu.Lock()
		if s.stopErr != nil {
			s.mu.Unlock()
			return s.stopErr
		}
		_ = s.output.Close()
		s.mu.Unlock()
	}
	return nil
}

func (m *Module) prepare(in RunInput) (string, []string, []string, error) {
	if in.PTY {
		return "", nil, nil, errs.New(errs.Unavailable, "pty_supervisor_required", "PTY 交互需要可靠的多进程组监督能力，当前阶段尚未就绪")
	}

	if in.Node != "" || (in.View != "" && in.View != "thread") {
		return "", nil, nil, errs.New(errs.Precondition, "no_sandbox", "阶段 B 仅开放本机人类 CLI 的 thread 执行")
	}
	if in.TimeoutMS < 0 || in.TimeoutMS > 86400000 {
		return "", nil, nil, errs.New(errs.InvalidInput, "invalid_timeout", "timeout_ms 必须在 0 到 86400000 之间")
	}
	if (len(in.Argv) == 0) == (in.Script == "") {
		return "", nil, nil, errs.New(errs.InvalidInput, "command_required", "argv 与 script 必须指定其中一项")
	}
	if filepath.IsAbs(in.Cwd) {
		return "", nil, nil, errs.New(errs.InvalidInput, "relative_cwd_required", "cwd 必须使用相对路径")
	}
	cwd, err := filepath.EvalSymlinks(filepath.Join(m.root, in.Cwd))
	if err != nil {
		return "", nil, nil, errs.New(errs.InvalidInput, "invalid_cwd", "cwd 必须是存在的目录")
	}
	rel, err := filepath.Rel(m.root, cwd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", nil, nil, errs.New(errs.PermissionDenied, "outside_root", "cwd 超出宿主提供的执行根")
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return "", nil, nil, errs.New(errs.InvalidInput, "invalid_cwd", "cwd 必须是存在的目录")
	}
	env := map[string]string{"PATH": "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "LANG": "C", "HOME": filepath.Join(m.state, "home"), "UNIMI_WS_ROOT": m.root}
	for name, value := range in.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
			return "", nil, nil, errs.New(errs.InvalidInput, "invalid_env", "环境变量名称或值不合法")
		}
		env[name] = value
	}
	env["UNIMI_WS_ROOT"] = m.root
	list := make([]string, 0, len(env))
	for name, value := range env {
		list = append(list, name+"="+value)
	}
	argv := in.Argv
	if in.Script != "" {
		argv = []string{"/bin/sh", "-c", in.Script}
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return "", nil, nil, errs.New(errs.InvalidInput, "invalid_command", "命令不能包含 NUL")
		}
	}
	if argv[0] == "" {
		return "", nil, nil, errs.New(errs.InvalidInput, "invalid_command", "命令名称不能为空")
	}
	argv = append([]string(nil), argv...)
	if !strings.ContainsRune(argv[0], filepath.Separator) {
		found := ""
		for _, dir := range filepath.SplitList(env["PATH"]) {
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(cwd, dir)
			}
			candidate := filepath.Join(dir, argv[0])
			info, err := os.Stat(candidate)
			if err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
				found = candidate
				break
			}
		}
		if found == "" {
			return "", nil, nil, errs.New(errs.NotFound, "command_not_found", "在显式 PATH 中找不到命令")
		}
		argv[0] = found
	}
	return cwd, argv, list, nil
}

func (m *Module) lookup(id string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return nil, errs.New(errs.NotFound, "exec_session_not_found", "本进程没有这个执行会话")
	}
	return s, nil
}
func (m *Module) input(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	in := args.(InputInput)
	if len(in.Data) > 4096 {
		return nil, errs.New(errs.InvalidInput, "input_too_large", "每次输入最多 4096 字节")
	}
	s, err := m.lookup(in.Work)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	file := s.input
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil, errs.New(errs.Precondition, "not_interactive", "命令已经退出")
	default:
	}
	if file == nil {
		return nil, errs.New(errs.Precondition, "not_interactive", "命令尚未接受输入")
	}

	return sendInput(ctx, file, in.Data, in.EOF)
}

// sendInput 用实际写入结果确认输入；开始写入后不把超时报告成可安全重试。
func sendInput(ctx context.Context, file io.WriteCloser, data string, eof bool) (InputOutput, error) {
	if err := ctx.Err(); err != nil {
		code := errs.Cancelled
		if err == context.DeadlineExceeded {
			code = errs.Timeout
		}
		return InputOutput{}, errs.New(code, "input_cancelled_before_write", "输入开始前已取消")
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := io.WriteString(file, data)
		if err == nil && eof {
			err = file.Close()
		}
		done <- result{n, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		_ = file.Close()
		select {
		case r = <-done:
		case <-time.After(time.Second):
			return InputOutput{}, effectError(errs.UnknownOutcome, "input_result_unknown", "输入结果不明，已关闭输入端；请核对原命令，勿重发")
		}
	}
	if r.err != nil || r.n != len(data) {
		return InputOutput{Written: r.n}, effectError(errs.UnknownOutcome, "input_result_unknown", "输入可能已部分生效，请核对原命令，勿重发")
	}
	return InputOutput{Written: r.n}, nil
}

func (s *session) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	original := len(data)
	remaining := int64(maxOutput) - s.size
	if int64(len(data)) > remaining {
		data = data[:remaining]
		s.truncated = true
	}
	if len(data) > 0 {
		n, err := s.output.WriteAt(data, s.size)
		s.size += int64(n)
		if err != nil {
			return original, err
		}
	}
	return original, nil
}
func effectError(code errs.Code, reason, message string) *errs.Error {
	e := errs.New(code, reason, message)
	e.SideEffect = errs.SideEffectPossible
	e.Retryable = false
	return e
}
func cancelled() error {
	return effectError(errs.Cancelled, "exec_cancelled", "执行进程组已停止")
}

var _ host.Module = (*Module)(nil)
var _ host.Reconciler = (*Module)(nil)
var _ io.Writer = (*session)(nil)

func (m *Module) run(ctx context.Context, args any, w host.WorkHandle) (result any, callErr error) {
	if !platformSupported {
		return nil, errs.New(errs.Precondition, "unsupported_platform", "本机执行目前只支持 macOS 与 Linux")
	}
	if w == nil {
		return nil, errs.New(errs.Unavailable, "work_handle_missing", "执行命令需要 Work 句柄")
	}
	in := args.(RunInput)
	cwd, argv, env, err := m.prepare(in)
	if err != nil {
		return nil, err
	}
	outputPath, err := m.outputPath(string(w.ID()))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errs.New(errs.Unavailable, "exec_closed", "执行插件已关闭")
	}
	file, err := os.OpenFile(outputPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		m.mu.Unlock()
		if errors.Is(err, os.ErrExist) {
			return nil, errs.New(errs.Conflict, "exec_output_exists", "当前 Work 已有输出文件，拒绝覆盖或重新执行")
		}
		return nil, errs.Wrap(err, errs.Unavailable, "output_create_failed", "创建执行输出失败")
	}
	s := &session{output: file, done: make(chan struct{}), state: "running", outputState: "available"}
	m.sessions[string(w.ID())] = s
	m.mu.Unlock()
	defer func() { s.mu.Lock(); s.state = resultState(callErr); s.mu.Unlock(); close(s.done) }()
	defer file.Close()
	select {
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errs.New(errs.Timeout, "exec_timeout_before_start", "命令在启动前已超时")
		}
		return nil, errs.New(errs.Cancelled, "cancelled_before_start", "执行前已取消")
	case <-w.Cancelled():
		return nil, errs.New(errs.Cancelled, "cancelled_before_start", "执行前已取消")
	case <-m.stop:
		return nil, errs.New(errs.Cancelled, "cancelled_before_start", "执行插件已关闭")
	default:
	}
	attempt, err := w.Intent("exec.run", map[string]any{"cwd": cwd, "command": filepath.Base(argv[0]), "pty": in.PTY, "output_work": string(w.ID())})
	if err != nil {
		return nil, err
	}
	w.Stage("exec.running", nil)
	exit, callErr := execute(ctx, in, cwd, argv, env, s, w.Cancelled(), m.stop)

	s.mu.Lock()
	if failure, ok := callErr.(*errs.Error); ok && failure.Code == errs.UnknownOutcome {
		s.stopErr = callErr
	}

	output := RunOutput{Work: string(w.ID()), ExitCode: exit, Cursor: s.size, Truncated: s.truncated, OutputState: "available"}
	s.mu.Unlock()
	output = syncOutput(ctx, output, file.Sync)
	s.mu.Lock()
	s.outputState = output.OutputState
	s.mu.Unlock()
	if err = w.Outcome(attempt, output, callErr); err != nil {
		return output, effectError(errs.UnknownOutcome, "exec_result_not_recorded", "执行结果无法持久化，请核对原任务")
	}
	return output, callErr
}

// syncOutput 单独记录输出持久性，不改变已经确认的执行结果。
func syncOutput(ctx context.Context, output RunOutput, sync func() error) RunOutput {
	if err := sync(); err != nil {
		output.OutputState = "unavailable"
		logging.Log(ctx).WarnContext(ctx, "exec.output_sync_failed", "work", output.Work, "cause", err)
	}
	return output
}
