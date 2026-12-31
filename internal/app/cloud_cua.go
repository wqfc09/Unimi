package app

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/artifact"
	"github.com/wqfc09/unimi/core/core/authz"
	"github.com/wqfc09/unimi/internal/cuaclient"
	"github.com/wqfc09/unimi/internal/cuaimage"
	"github.com/wqfc09/unimi/internal/unimissh"
	desktopagent "github.com/wqfc09/unimi/plugins/computer-use/agent"
	"github.com/wqfc09/unimi/plugins/runtime-agent-env/cloud"
)

// 原生图像与 JSON Base64 互斥，模型文本仅包含小字段。
type desktopReply struct {
	Links     []imageLink       `json:"links,omitempty"`
	Session   string            `json:"session,omitempty"`
	Text      string            `json:"text"`
	Failed    bool              `json:"failed,omitempty"`
	Images    []cuaclient.Image `json:"-"`
	Base64    []cuaclient.Image `json:"images,omitempty"`
	ImageInfo []cuaimage.Info   `json:"image_info,omitempty"`
}

type imageLink struct {
	URL       string `json:"url"`
	ExpiresIn int    `json:"expires_in"`
	cuaimage.Info
}

type desktopSession struct {
	binding, owner, token string
	lifetime              context.Context
	stop                  context.CancelFunc
	client                *cuaclient.Session
	busy                  bool
}

type desktopSessions struct {
	images    *artifact.Store
	publicURL string
	mu        sync.Mutex
	byNode    map[string]*desktopSession
}

// 每个目标节点同一时刻只接收一条桌面连接。即使是同一 OAuth 客户端，不同任务也必须带回原会话标识。
func (d *desktopSessions) invoke(ctx context.Context, ssh unimissh.ClientConfig, b cloud.Binding, input any) (any, error) {
	grant := cloud.Lifetime(ctx)
	if grant == nil || grant.Err() != nil {
		return nil, errs.New(errs.PermissionDenied, "desktop_paused", "桌面授权已暂停")
	}
	owner := authz.Identity(ctx).Client
	if _, ok := input.(desktopagent.CUAReferenceInput); ok {
		return d.open(ctx, grant, ssh, b, owner)
	}
	var token string
	run, execute := input.(desktopagent.CUARunInput)
	if execute {
		mode, err := b.ImageMode(run.ImageMode)
		if err != nil {
			return nil, err
		}
		if mode == "link" && d.images == nil {
			return nil, errs.New(errs.Unavailable, "image_link_unavailable", "未配置图片交付地址")
		}
		run.ImageMode = mode
		token = run.Session
	} else {
		token = input.(desktopagent.CUAResetInput).Session
	}
	d.mu.Lock()
	s := d.byNode[b.Node]
	if s == nil || s.token != token || s.owner != owner || s.binding != b.ID || s.lifetime.Err() != nil {
		d.mu.Unlock()
		return nil, errs.New(errs.PermissionDenied, "desktop_session_required", "需要本次任务的有效桌面会话，请重新获取 API 参考")
	}
	if !execute {
		delete(d.byNode, b.Node)
		s.stop()
		d.mu.Unlock()
		return desktopReply{Text: "桌面会话已结束。后续操作需要新会话。"}, nil
	}
	if s.busy {
		d.mu.Unlock()
		return nil, desktopBusy()
	}
	s.busy = true
	d.mu.Unlock()
	onCancel := context.AfterFunc(ctx, s.stop)
	args := map[string]any{"code": run.Code, "description": run.Description, "timeoutMs": 35000}
	var reply cuaclient.Result
	var err error
	if run.ImageMode == "jpeg" || run.ImageMode == "base64" || run.ImageMode == "link" {
		reply, err = s.client.RunJPEG(ctx, args)
	} else {
		reply, err = s.client.Call(ctx, "cua_run_code", args)
	}
	onCancel()
	d.mu.Lock()
	s.busy = false
	d.mu.Unlock()
	if err != nil || s.lifetime.Err() != nil || ctx.Err() != nil {
		s.stop()
		failure := errs.New(errs.UnknownOutcome, "desktop_result_unknown", "连接已断开或执行被中止。先核对目标窗口和操作结果，再决定是否继续")
		failure.SideEffect = errs.SideEffectPossible
		return nil, failure
	}
	result := desktopReply{Session: s.token, Text: reply.Text, Failed: reply.IsError}
	switch run.ImageMode {
	case "link":
		for _, image := range reply.Images {
			key, err := d.images.Put(grant, image.Data)
			if err != nil {
				failure := errs.New(errs.UnknownOutcome, "image_delivery_failed", "桌面操作已发出，图片暂时无法交付。请先核对操作，勿重放")
				failure.SideEffect = errs.SideEffectPossible
				return nil, failure
			}
			result.Links = append(result.Links, imageLink{URL: d.publicURL + "/raw/" + key + ".jpg", ExpiresIn: 300, Info: image.Info})
		}
	case "base64":
		result.Base64 = reply.Images
	default:
		result.Images = reply.Images
		for _, img := range reply.Images {
			result.ImageInfo = append(result.ImageInfo, img.Info)
		}
	}
	return result, nil
}

func desktopBusy() error {
	return errs.New(errs.Conflict, "desktop_busy", "目标桌面正在使用，请等待原操作结束或由原任务释放")
}

func (d *desktopSessions) open(ctx, grant context.Context, ssh unimissh.ClientConfig, b cloud.Binding, owner string) (any, error) {
	d.mu.Lock()
	if d.byNode == nil {
		d.byNode = make(map[string]*desktopSession)
	}
	if old := d.byNode[b.Node]; old != nil && old.lifetime.Err() == nil {
		d.mu.Unlock()
		return nil, desktopBusy()
	}
	lifetime, stop := context.WithTimeout(grant, 5*time.Minute)
	s := &desktopSession{binding: b.ID, owner: owner, token: rand.Text(), lifetime: lifetime, stop: stop, busy: true}
	d.byNode[b.Node] = s
	d.mu.Unlock()
	// 建连期间仍响应本次请求取消，成功后由授权、绝对期限或对端断开接管。
	onCancel := context.AfterFunc(ctx, stop)
	defer onCancel()
	ready := false
	defer func() {
		if !ready {
			stop()
		}
		d.mu.Lock()
		s.busy = false
		d.mu.Unlock()
	}()
	stream, err := ssh.OpenCUAImages(lifetime)
	if err != nil {
		return nil, errs.New(errs.Unavailable, "desktop_unavailable", "无法打开目标机 UnimiSSH 桌面子系统，请检查本机启动状态和桌面占用")
	}
	s.client, err = cuaclient.Open(ctx, stream)
	if err != nil {
		return nil, errs.New(errs.Unavailable, "desktop_handshake_failed", "DSH 桌面服务未能完成协议协商")
	}
	go func() {
		_ = s.client.Wait()
		stop()
		d.mu.Lock()
		if d.byNode[b.Node] == s {
			delete(d.byNode, b.Node)
		}
		d.mu.Unlock()
	}()
	reply, err := s.client.Call(ctx, "cua_get_api_reference", nil)
	if err != nil || reply.IsError || lifetime.Err() != nil {
		return nil, errs.New(errs.Unavailable, "desktop_reference_failed", "无法获取 DSH 桌面 API 参考")
	}
	ready = true
	return desktopReply{Session: s.token, Text: reply.Text}, nil
}
