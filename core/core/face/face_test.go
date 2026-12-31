package face

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMountRejectsFramingOutsideFace(t *testing.T) {
	admin := NewMux(Admin)
	if err := admin.Mount("GET /api/events", SSE, http.NotFoundHandler()); err == nil {
		t.Fatal("admin face accepted sse")
	}
	client := NewMux(Client)
	if err := client.Mount("GET /api/events", SSE, http.NotFoundHandler()); err != nil {
		t.Fatal(err)
	}
	if err := client.Mount("GET /node", TerminalWS, http.NotFoundHandler()); err == nil {
		t.Fatal("terminal framing on non-terminal route")
	}
	if err := client.Mount("GET /node", WS, http.NotFoundHandler()); err == nil {
		t.Fatal("client face accepted ws")
	}
	if err := client.Mount("GET /api/events", SSE, http.NotFoundHandler()); err == nil {
		t.Fatal("duplicate mount accepted")
	}
	if got := client.Routes(); len(got) != 1 || got[0].Framing != SSE {
		t.Fatalf("routes = %+v", got)
	}
}

func TestRegistryTracksAndForgetsListeners(t *testing.T) {
	registry := NewRegistry()
	listener, err := registry.ListenTCP(context.Background(), Client, "127.0.0.1:0", "core")
	if err != nil {
		t.Fatal(err)
	}
	list := registry.List()
	if len(list) != 1 || list[0].Face != Client || list[0].Address != listener.Addr().String() {
		t.Fatalf("list = %+v", list)
	}
	_ = listener.Close()
	_ = listener.Close()
	if len(registry.List()) != 0 {
		t.Fatal("closed listener still listed")
	}
}

func TestUnixListenerAcceptsSameUser(t *testing.T) {
	dir, err := os.MkdirTemp("", "face")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "a.sock")
	registry := NewRegistry()
	listener, err := registry.ListenUnix(context.Background(), Admin, path, "core")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket mode = %v, %v", info.Mode(), err)
	}
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err
	}()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("same-user connection was not accepted")
	}
}

func TestUnixFDListenerRejectsDifferentPeerUID(t *testing.T) {
	dir, err := os.MkdirTemp("", "face")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "fd.sock")
	registry := NewRegistry()
	listener, err := registry.ListenUnix(context.Background(), Admin, path, "keynode", UnixFD)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// 保留内核报告的真实对端 uid，模拟服务端要求另一个 uid。
	listener.(*tracked).Listener.(*sameUser).uid = os.Getuid() + 1
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, _ := listener.Accept()
		accepted <- conn
	}()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("未断开 uid 不匹配的连接：%v", err)
	}
	_ = listener.Close()
	if conn := <-accepted; conn != nil {
		conn.Close()
		t.Fatal("uid 不匹配的连接进入了应用")
	}
}

func TestRateLimitPerIP(t *testing.T) {
	handler := RateLimit(1, 2, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	codes := []int{}
	for range 3 {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/pair", nil)
		request.RemoteAddr = "203.0.113.9:4000"
		handler.ServeHTTP(recorder, request)
		codes = append(codes, recorder.Code)
	}
	if codes[0] != http.StatusNoContent || codes[1] != http.StatusNoContent || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("codes = %v", codes)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/pair", nil)
	request.RemoteAddr = "203.0.113.10:4000"
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatal("limit leaked across IPs")
	}
}
