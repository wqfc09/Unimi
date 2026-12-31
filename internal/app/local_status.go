package app

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/resource/peer"
)

// 只保存节点的已有观测时间。每次读取都由源节点重新筛选可见工作区。
func (m *nodeChannels) directoryNodes(ctx context.Context) ([]workspaceNode, error) {
	rows, err := m.state.DB().QueryContext(ctx, `SELECT n.id,n.label,s.last_seen_at
		FROM res_node n LEFT JOIN sync_peer s ON s.peer=n.id
		WHERE n.state='trusted' ORDER BY n.is_self DESC,n.label,n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nodes := []workspaceNode{}
	for rows.Next() {
		n := workspaceNode{Status: "offline", Workspaces: []workspaceItem{}}
		var seen sql.NullInt64
		if err := rows.Scan(&n.Node, &n.Label, &seen); err != nil {
			return nil, err
		}
		if seen.Valid {
			at := time.UnixMilli(seen.Int64).UTC()
			n.LastSeen = &at
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

func (n *workspaceNode) applyCatalog(result op.Result) {
	n.Status = "unavailable"
	if result.Err != nil {
		switch {
		case result.Err.Code == errs.PermissionDenied:
			n.Online, n.Status = true, "denied"
		case result.Err.Code == errs.NotFound:
			n.Online = true
		case result.Err.Reason == "reverse_peer_offline" || result.Err.Reason == "peer_route_missing" ||
			result.Err.Reason == "node_channel_lost" || result.Err.Reason == "channel_closed":
			n.Online, n.Status = false, "offline"
		}
		return
	}
	var items []workspaceItem
	if decodeWorkspaceData(result.Data, &items) && items != nil {
		n.Online, n.Status, n.Workspaces = true, "ready", items
	}
}

// 本机面板只通过已建立的显式线路读取目录。读不到目录时保留节点，不复用旧权限。
func (m *nodeChannels) localStatus(sshFrom []string) op.Def {
	return op.Def{Name: "local.status", Summary: "本机查看工作区、已连接节点的授权目录和允许访问 SSH 的节点", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Handler: func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
		workspaces, err := visibleWorkspaces(ctx, m.state)
		if err != nil {
			return nil, err
		}
		nodes, err := m.directoryNodes(ctx)
		if err != nil {
			return nil, err
		}
		peers := slices.DeleteFunc(nodes, func(n workspaceNode) bool { return n.Node == m.node })
		connected := map[string]*peer.Channel{}
		m.mu.Lock()
		for ch := range m.active {
			select {
			case <-ch.Done():
				continue
			default:
			}
			id := ch.Session().Node
			current := connected[id]
			if current == nil || m.allowed(id, ch.SocketPath().Route, "control") && (m.outbound[id] == ch || !m.allowed(id, current.SocketPath().Route, "control")) {
				connected[id] = ch
			}
		}
		m.mu.Unlock()
		var group sync.WaitGroup
		for i := range peers {
			n := &peers[i]
			n.Managed = len(m.routes[n.Node]) > 0 || m.reverse[n.Node]
			ch := connected[n.Node]
			if ch == nil {
				m.mu.Lock()
				n.LastError = m.lastFailures[n.Node]
				m.mu.Unlock()
				continue
			}
			group.Go(func() {
				callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				m.inspectConnection(callCtx, n, ch)
			})
		}
		group.Wait()
		return map[string]any{"default_server": m.topology.DefaultServer, "devices": m.topology.Devices, "node": m.node, "workspaces": workspaces, "connected": slices.Sorted(maps.Keys(connected)), "peers": peers, "ssh_from": append([]string{}, sshFrom...)}, nil
	}}
}

func (m *nodeChannels) inspectConnection(ctx context.Context, n *workspaceNode, ch *peer.Channel) {
	m.mu.Lock()
	n.Route = m.routeKinds[ch]
	m.mu.Unlock()
	n.Network = m.networkView(ch)
	n.Online, n.Status = true, "unavailable"
	if n.Route == "" {
		n.Route = "reverse"
		if !m.reverse[n.Node] {
			return
		}
	}
	start := time.Now()
	result := m.callOn(ctx, nodeCallRequest{Target: n.Node, Request: op.Request{Name: "workspace.list"}}, ch)
	n.applyCatalog(result)
	if n.Status == "ready" {
		ms := time.Since(start).Milliseconds()
		n.LatencyMS = &ms
	} else if result.Err != nil && n.Status != "denied" {
		switch result.Err.Reason {
		case "node_channel_lost", "channel_closed", "reverse_peer_offline", "peer_route_missing", "traffic_route_unavailable":
			n.LastError = result.Err.Reason
		default:
			n.LastError = string(result.Err.Code)
		}
	}
}

type localConnectInput struct {
	Node string `json:"node"`
}

func (m *nodeChannels) localConnect() op.Def {
	return op.Def{Name: "local.connect", Summary: "连接已配置的节点并检查授权目录", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: localConnectInput{}, Output: workspaceNode{}, Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
		target := args.(localConnectInput).Node
		if len(m.routes[target]) == 0 && !m.reverse[target] {
			return nil, errs.New(errs.Unavailable, "peer_route_missing", "没有该节点的已配置线路")
		}
		if !m.begin() {
			return nil, errs.New(errs.Unavailable, "node_channel_stopping", "节点服务正在结束")
		}
		defer m.workers.Done()
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		// 在连接前核对当前信任，不能通过输入临时指定主机或端口。
		if _, err := peer.NewTrust(m.state).PublicKey(ctx, target); err != nil {
			return nil, err
		}
		ch, err := m.connectionContext(ctx, target)
		if err != nil {
			return nil, err
		}
		n := workspaceNode{Node: target, Managed: true, Workspaces: []workspaceItem{}}
		m.inspectConnection(ctx, &n, ch)
		return n, nil
	}}
}
