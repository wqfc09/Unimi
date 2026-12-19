package sandbox

import (
	"context"
	"net"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/core/contract/errs"
	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

const (
	linuxEgressSocket = linuxRuntimeRoot + "/egress.sock"
	linuxEgressHelper = linuxRuntimeRoot + "/unimi-sandbox"
)

func linuxEgressPolicy(network role.NetSpec, endpoints []egress.Endpoint) (egress.Config, error) {
	config := egress.Config{Policy: network.Policy}
	if network.Proxy != "" {
		return config, errs.New(errs.InvalidInput, "external_egress_proxy_unsupported", "尚不支持外部代理转发，network.proxy 必须为空")
	}
	switch network.Policy {
	case "none":
		if len(network.Allow) > 0 {
			return config, errs.New(errs.InvalidInput, "unused_network_rules", "none 策略不接受例外清单")
		}
	case "public_no_lan", "unimi_only":
		for _, raw := range network.Allow {
			endpoint, err := egress.ParseEndpoint(raw)
			if err != nil {
				return config, errs.New(errs.InvalidInput, "invalid_egress_endpoint", "network.allow 只接受严格 host:port 精确项，IPv6 必须使用方括号")
			}
			config.Allow = append(config.Allow, endpoint)
		}
		if network.Policy == "unimi_only" && len(config.Allow) > 0 {
			return config, errs.New(errs.InvalidInput, "unimi_only_allow_unsupported", "unimi_only 只接受监督器显式 UnimiEndpoints")
		}
		config.UnimiEndpoints = append([]egress.Endpoint{}, endpoints...)
	default:
		return config, errs.New(errs.Precondition, "linux_supervisor_network_unsupported", "监督切片仅支持 none、public_no_lan 与 unimi_only")
	}
	return config, nil
}

type linuxEgressChannel struct {
	proxy  *egress.Proxy
	socket string
	done   chan struct{}
}

func newLinuxEgressChannel(dir string, network role.NetSpec, endpoints []egress.Endpoint) (*linuxEgressChannel, error) {
	config, err := linuxEgressPolicy(network, endpoints)
	if err != nil {
		return nil, err
	}
	if network.Policy == "none" {
		return nil, nil
	}
	if err := privateLinuxSupervisorPath(dir, true); err != nil {
		return nil, err
	}
	proxy, err := egress.New(config)
	if err != nil {
		return nil, errs.Wrap(err, errs.InvalidInput, "invalid_egress_policy", "出口授权项无效")
	}
	socket := filepath.Join(dir, "egress.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		proxy.Close()
		return nil, err
	}
	if err = os.Chmod(socket, 0600); err != nil {
		listener.Close()
		proxy.Close()
		return nil, err
	}
	channel := &linuxEgressChannel{proxy: proxy, socket: socket, done: make(chan struct{})}
	go func() {
		defer close(channel.done)
		defer listener.Close()
		_ = proxy.Serve(context.Background(), listener)
	}()
	return channel, nil
}

func (channel *linuxEgressChannel) close() {
	channel.proxy.Close()
	<-channel.done
}

func (channel *linuxEgressChannel) mounts(helper string) ([]string, error) {
	select {
	case <-channel.done:
		return nil, errs.New(errs.Unavailable, "egress_channel_closed", "宿主出口代理已经关闭")
	default:
	}
	return []string{"--ro-bind", channel.socket, linuxEgressSocket, "--ro-bind", helper, linuxEgressHelper}, nil
}
