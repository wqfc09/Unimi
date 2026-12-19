package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"

	"github.com/wqfc09/unimi/core/contract/op"
)

// Call 通过指定Home的本机socket调用已运行服务。
func Call(ctx context.Context, home string, request op.Request) (op.Result, error) {
	if len(request.Args) == 0 {
		request.Args = json.RawMessage(`{}`)
	}
	return callPrivate(ctx, home, "/invoke", request)
}

// CallNode 通过私有Unix入口以已认证本机身份调用显式配置的目标节点。
func CallNode(ctx context.Context, home, target string, request op.Request) (op.Result, error) {
	if len(request.Args) == 0 {
		request.Args = json.RawMessage(`{}`)
	}
	return callPrivate(ctx, home, "/node/invoke", nodeCallRequest{Target: target, Request: request})
}

func callPrivate(ctx context.Context, home, path string, input any) (op.Result, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return op.Result{}, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dial net.Dialer
		return dial.DialContext(ctx, "unix", SocketPath(home))
	}}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://unimi"+path, bytes.NewReader(data))
	if err != nil {
		return op.Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return op.Result{}, err
	}
	defer response.Body.Close()
	var result op.Result
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	err = decoder.Decode(&result)
	return result, err
}
