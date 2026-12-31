package unimissh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// 只有在远端明确拒绝新任务或尚未写入启动请求时，调用方才能断言没有启动进程。
var ErrJobNotStarted = errors.New("SSH 后台命令未获受理")
var ErrJobDetached = errors.New("入口停止观察远端命令")
var ErrJobMissing = errors.New("执行节点未保留该任务回执")

// FollowJob 在首次提交后只发送带原游标的 attach，哪怕首个响应丢失。
// command 为空时从一开始就只允许观察，不向执行节点发送原命令。
func (cfg ClientConfig) FollowJob(ctx context.Context, token, command string, cursor int, out io.Writer) (CommandResult, error) {
	return cfg.FollowMirroredJob(ctx, token, command, cursor, out, nil)
}

// FollowMirroredJob 仅在首次启动附带检查点。断线后只按原尝试附着，不能覆盖后续进度。
func (cfg ClientConfig) FollowMirroredJob(ctx context.Context, token, command string, cursor int, out io.Writer, mirror *JobMirror) (CommandResult, error) {
	if out == nil {
		out = io.Discard
	}
	req := jobRequest{Action: "attach", Token: token, Cursor: cursor}
	if command != "" {
		req.Action, req.Command, req.Mirror = "start", command, mirror
	}
	// 首帧丢失时依靠外层 Work 时限。收到执行端期限后，以远端的保留窗口为准。
	var until time.Time
	delay := 250 * time.Millisecond
	for {
		wasStart := req.Action == "start"
		result, retry, err := cfg.followSession(ctx, &req, out, &until)
		if err == nil {
			return result, nil
		}
		if wasStart && req.Action == "start" {
			return CommandResult{}, ErrJobNotStarted
		}
		if ctx.Err() != nil {
			return CommandResult{}, cfg.stopJob(ctx, token)
		}
		if !retry || !until.IsZero() && time.Now().After(until) {
			return CommandResult{}, err
		}
		select {
		case <-time.After(delay):
			delay = min(2*delay, 5*time.Second)
		case <-ctx.Done():
			return CommandResult{}, cfg.stopJob(ctx, token)
		}
	}
}

func (cfg ClientConfig) followSession(ctx context.Context, req *jobRequest, out io.Writer, until *time.Time) (CommandResult, bool, error) {
	var zero CommandResult
	link, closeLink := context.WithCancel(ctx)
	defer closeLink()
	// 服务端空闲时仍有心跳，避免死连接无限占住观察者。
	timer := time.AfterFunc(15*time.Second, closeLink)
	defer timer.Stop()
	stream, err := cfg.openSubsystem(link, jobSubsystem)
	if err != nil {
		return zero, true, err
	}
	defer stream.Close()
	sending := *req
	req.Action, req.Command, req.Mirror = "attach", "", nil
	if err := json.NewEncoder(stream).Encode(sending); err != nil {
		return zero, true, err
	}
	decoder := json.NewDecoder(stream)
	for {
		var frame jobFrame
		if err := decoder.Decode(&frame); err != nil {
			return zero, true, err
		}
		timer.Reset(15 * time.Second)
		if frame.Error != "" {
			if frame.Error == "missing" {
				return zero, false, ErrJobMissing
			}
			if sending.Action == "start" && (frame.Error == "busy" || frame.Error == "start_failed") {
				return zero, false, ErrJobNotStarted
			}
			return zero, false, errors.New("执行节点拒绝接回后台任务")
		}
		if frame.Remaining > 0 && until.IsZero() {
			*until = time.Now().Add(min(frame.Remaining, MaxWorkTimeout) + JobRetention)
		}
		if len(frame.Output) > 0 {
			if len(frame.Output) > outputLimit-req.Cursor {
				return zero, false, errors.New("远端任务输出超限")
			}
			n, err := out.Write(frame.Output)
			if err != nil {
				return zero, false, err
			}
			if n != len(frame.Output) {
				return zero, false, io.ErrShortWrite
			}
			req.Cursor += n
		}
		if frame.Result != nil {
			return *frame.Result, false, nil
		}
	}
}

// 显式取消和绑定撤销另开已认证通道，普通订阅中断不触发停止。
func (cfg ClientConfig) stopJob(parent context.Context, token string) error {
	if errors.Is(context.Cause(parent), ErrJobDetached) {
		return ErrJobDetached
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 4*time.Second)
	defer cancel()
	// 断线与取消可能同时发生，只重试停止请求，留给节点通道短暂重连时间。
	for {
		req := jobRequest{Action: "cancel", Token: token}
		var until time.Time
		_, retry, err := cfg.followSession(ctx, &req, io.Discard, &until)
		if err == nil {
			return parent.Err()
		}
		if !retry && !errors.Is(err, ErrJobMissing) {
			return errors.Join(parent.Err(), err)
		}
		select {
		case <-ctx.Done():
			return errors.Join(parent.Err(), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ObserveJob 单次取样，断线和取消查询均不会停止远端任务。
func (cfg ClientConfig) ObserveJob(ctx context.Context, token string) (JobObservation, error) {
	return cfg.SyncJob(ctx, token, nil)
}

// SyncJob 仅在原令牌对应的回执仍存在时更新内存镜像。
func (cfg ClientConfig) SyncJob(ctx context.Context, token string, mirror *JobMirror) (JobObservation, error) {
	stream, err := cfg.openSubsystem(ctx, jobSubsystem)
	if err != nil {
		return JobObservation{}, err
	}
	defer stream.Close()
	if err = json.NewEncoder(stream).Encode(jobRequest{Action: "status", Token: token, Mirror: mirror}); err != nil {
		return JobObservation{}, err
	}
	var frame jobFrame
	if err = json.NewDecoder(io.LimitReader(stream, 4096)).Decode(&frame); err != nil {
		return JobObservation{}, err
	}
	if frame.Error == "missing" {
		return JobObservation{}, ErrJobMissing
	}
	if frame.Error != "" || frame.Observation == nil || frame.Observation.OutputBytes < 0 || frame.Observation.OutputBytes > outputLimit {
		return JobObservation{}, errors.New("执行节点没有返回有效的任务进度")
	}
	if m := frame.Observation.Mirror; m != nil && (!m.accepts(mirror) || mirror != nil && (m.Version != mirror.Version || m.Uncertain != mirror.Uncertain || len(m.Receipts) != len(mirror.Receipts))) {
		return JobObservation{}, errors.New("执行节点镜像与权威回执不一致")
	}
	return *frame.Observation, nil
}
