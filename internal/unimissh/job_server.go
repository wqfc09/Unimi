//go:build !windows

package unimissh

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const (
	jobReservation = 3 * outputLimit
	jobBudget      = 48 << 20
)

// 每个 Serve 独立持有任务和配额，SSH 会话只订阅输出。
type jobServer struct {
	sync.WaitGroup
	ctx           context.Context
	cfg           ServerConfig
	mu            sync.Mutex
	jobs          map[string]*serverJob
	running, used int
}

type serverJob struct {
	mirror   *JobMirror
	deadline time.Time
	cancel   context.CancelFunc
	expires  time.Time // 由 jobServer.mu 保护
	mu       sync.Mutex
	output   []byte
	changed  chan struct{}
	result   *CommandResult
}

func (s *jobServer) init(ctx context.Context, cfg ServerConfig) {
	s.ctx, s.cfg = ctx, cfg
	s.jobs = make(map[string]*serverJob)
	s.Go(func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				s.mu.Lock()
				s.prune(now)
				s.mu.Unlock()
			}
		}
	})
}

func (s *jobServer) prune(now time.Time) {
	for token, j := range s.jobs {
		if !j.expires.IsZero() && !now.Before(j.expires) {
			delete(s.jobs, token)
			s.used -= j.size()
		}
	}
}

func (j *serverJob) size() int {
	return len(j.output) + len(j.result.Stdout) + len(j.result.Stderr)
}

// 只追加数据，已发布的切片可在锁外编码，慢订阅者不会拖住命令。
func (j *serverJob) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if left := outputLimit - len(j.output); left > 0 {
		j.output = append(j.output, p[:min(left, len(p))]...)
		close(j.changed)
		j.changed = make(chan struct{})
	}
	return len(p), nil
}

func (s *jobServer) handle(r jobRequest) (*serverJob, string) {
	if len(r.Token) != 64 || strings.Trim(r.Token, "0123456789abcdef") != "" || r.Cursor < 0 {
		return nil, "invalid"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(time.Now())
	j := s.jobs[r.Token]
	switch r.Action {
	case "attach", "cancel", "status":
		if j == nil {
			return nil, "missing"
		}
		if r.Action == "cancel" {
			j.cancel()
		}
		return j, ""
	case "start":
		if r.Command == "" || r.Cursor != 0 || r.Mirror != nil && !r.Mirror.accepts(nil) {
			return nil, "invalid"
		}
		if j != nil {
			return nil, "duplicate"
		}
	default:
		return nil, "invalid"
	}
	// 启动前预留三个输出缓冲区，完成后只计实际数据，保留期内不提前淘汰。
	if s.running >= 16 || len(s.jobs) >= 1024 || s.used+jobReservation > jobBudget {
		return nil, "busy"
	}
	cmd, err := bashCommand(s.cfg.Root, r.Command)
	if err != nil || s.ctx.Err() != nil {
		return nil, "start_failed"
	}
	j = &serverJob{mirror: r.Mirror, changed: make(chan struct{})}
	var stdout, stderr strings.Builder
	out := &commandOutput{dst: io.MultiWriter(&stdout, j), left: outputLimit}
	errOut := &commandOutput{dst: io.MultiWriter(&stderr, j), left: outputLimit}
	cmd.Stdout, cmd.Stderr = out, errOut
	if cmd.Start() != nil {
		return nil, "start_failed"
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.WorkTimeout)
	j.cancel = cancel
	j.deadline, _ = ctx.Deadline()
	s.jobs[r.Token] = j
	s.running++
	s.used += jobReservation
	s.Go(func() {
		defer cancel()
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		code := 0
		select {
		case <-ctx.Done():
			unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
			<-done
			code = processExitCode(cmd)
			if ctx.Err() == context.DeadlineExceeded {
				code = 124
			}
		case <-done:
			code = processExitCode(cmd)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.result = &CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: code,
			Truncated: out.truncated || errOut.truncated || stdout.Len()+stderr.Len() > outputLimit}
		j.expires = time.Now().Add(JobRetention)
		s.running--
		s.used += j.size() - jobReservation
		close(j.changed)
	})
	return j, ""
}

func (s *jobServer) serve(ch ssh.Channel, requests <-chan *ssh.Request) {
	enc := json.NewEncoder(ch)
	var req jobRequest
	if json.NewDecoder(io.LimitReader(ch, 2<<20)).Decode(&req) != nil {
		enc.Encode(jobFrame{Error: "invalid"})
		return
	}
	j, problem := s.handle(req)
	if problem != "" {
		enc.Encode(jobFrame{Error: problem})
		return
	}
	if req.Action == "status" {
		j.mu.Lock()
		if req.Mirror != nil {
			if !req.Mirror.accepts(j.mirror) {
				j.mu.Unlock()
				enc.Encode(jobFrame{Error: "mirror_conflict"})
				return
			}
			j.mirror = req.Mirror
		}
		view := JobObservation{OutputBytes: len(j.output), Mirror: j.mirror}
		if j.result != nil {
			code := j.result.ExitCode
			view.ExitCode = &code
		}
		j.mu.Unlock()
		enc.Encode(jobFrame{Observation: &view})
		return
	}
	heartbeat := time.NewTicker(3 * time.Second)
	defer heartbeat.Stop()
	for {
		j.mu.Lock()
		if req.Cursor > len(j.output) {
			j.mu.Unlock()
			enc.Encode(jobFrame{Error: "invalid"})
			return
		}
		frame := jobFrame{Output: j.output[req.Cursor:], Result: j.result}
		if j.result == nil {
			frame.Remaining = max(0, time.Until(j.deadline))
		}
		req.Cursor = len(j.output)
		changed := j.changed
		j.mu.Unlock()
		if enc.Encode(frame) != nil || frame.Result != nil {
			return
		}
		select {
		case <-changed:
		case <-heartbeat.C:
		case r, ok := <-requests:
			if !ok {
				return
			}
			r.Reply(false, nil)
		}
	}
}
