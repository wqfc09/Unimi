package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/face"
)

type clientFaceFixture struct {
	home, address string
	stop          func()
}

func setupClientFace(t *testing.T) *clientFaceFixture {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "unimi-client-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := &clientFaceFixture{home: root + "/h", address: pairingAddress(t)}
	f.stop = nodeEntryService(t, f.home, "node_client", "", ServeOptions{ClientListen: f.address})
	return f
}

// login 走完整的一次性链接流程，返回会话 cookie。
func (f *clientFaceFixture) login(t *testing.T) *http.Cookie {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return loginThroughClient(t, f.home, "http://"+f.address, client)
}

func loginThroughClient(t *testing.T, home, base string, client *http.Client) *http.Cookie {
	t.Helper()
	result, err := RequestLoginLink(context.Background(), home)
	if err != nil || result.Err != nil {
		t.Fatal(err, result.Err)
	}
	encoded, _ := json.Marshal(result.Data)
	var link LoginLink
	if err := json.Unmarshal(encoded, &link); err != nil || !strings.HasPrefix(link.URL, base+"/setup?t=") {
		t.Fatal("登录链接未使用客户端对外地址")
	}
	response, err := client.Get(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/" {
		t.Fatalf("setup status = %d", response.StatusCode)
	}
	var session *http.Cookie
	for _, cookie := range response.Cookies() {
		if cookie.Name == sessionCookie {
			session = cookie
		}
	}
	if session == nil || !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Value == "" {
		t.Fatal("浏览器会话缺失或 Cookie 属性无效")
	}
	again, err := client.Get(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	again.Body.Close()
	if again.StatusCode != http.StatusBadRequest {
		t.Fatal("one-time link was accepted twice", again.StatusCode)
	}
	return session
}

func (f *clientFaceFixture) do(t *testing.T, method, path string, body []byte, cookie *http.Cookie, header map[string]string) (int, op.Result, http.Header) {
	t.Helper()
	request, err := http.NewRequest(method, "http://"+f.address+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	for key, value := range header {
		request.Header.Set(key, value)
	}
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result op.Result
	_ = json.NewDecoder(response.Body).Decode(&result)
	return response.StatusCode, result, response.Header
}

func TestClientFaceBrowserSessionInvokeAndLogout(t *testing.T) {
	f := setupClientFace(t)
	if status, result, _ := f.do(t, http.MethodPost, "/api/invoke", []byte(`{"name":"hub.overview"}`), nil, nil); status != http.StatusUnauthorized || result.Err == nil || result.Err.Reason != "login_required" {
		t.Fatalf("anonymous invoke = %d %+v", status, result.Err)
	}
	cookie := f.login(t)
	status, result, header := f.do(t, http.MethodGet, "/api/session", nil, cookie, nil)
	if status != http.StatusOK || result.Err != nil || !strings.Contains(header.Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatalf("session = %d %+v", status, result.Err)
	}
	if data, _ := result.Data.(map[string]any); data["node"] != "node_client" || data["owner"] != true {
		t.Fatalf("session data = %+v", result.Data)
	}
	// 完整 op.Result；操作错误一律 200 + error。
	status, result, _ = f.do(t, http.MethodPost, "/api/invoke", []byte(`{"name":"hub.overview"}`), cookie, nil)
	if status != http.StatusOK || result.Err != nil || result.Op == "" || result.Data == nil {
		t.Fatalf("hub.overview = %d %+v", status, result.Err)
	}
	status, result, _ = f.do(t, http.MethodPost, "/api/invoke", []byte(`{"name":"no.such.op"}`), cookie, nil)
	if status != http.StatusOK || result.Err == nil {
		t.Fatalf("unknown op = %d %+v", status, result)
	}
	if status, _, _ := f.do(t, http.MethodPost, "/api/invoke", []byte(`{"name":"hub.overview"}`), cookie, map[string]string{"Origin": "https://evil.test"}); status != http.StatusUnauthorized {
		t.Fatal("cross-origin cookie request accepted", status)
	}
	if status, _, _ := f.do(t, http.MethodPost, "/api/invoke", []byte(`{"name":"hub.overview"}`), cookie, map[string]string{"Sec-Fetch-Site": "cross-site"}); status != http.StatusUnauthorized {
		t.Fatal("cross-site cookie request accepted", status)
	}
	if status, _, _ := f.do(t, http.MethodGet, "/api/session", nil, cookie, map[string]string{"Host": "evil.test"}); status != http.StatusOK {
		// Host 头由 http.Client 从 URL 决定；单独校验 Host 见 TestClientFaceRejectsForeignHost。
		t.Fatal(status)
	}
	listeners := nodeEntryLocal(t, f.home, op.Request{Name: "hub.listeners", Args: json.RawMessage(`{}`)})
	encoded, _ := json.Marshal(listeners.Data)
	var diag struct {
		Listeners []face.Listener         `json:"listeners"`
		Routes    map[string][]face.Route `json:"routes"`
	}
	if err := json.Unmarshal(encoded, &diag); err != nil || len(diag.Listeners) != 2 || diag.Listeners[0].Face != face.Admin || diag.Listeners[1].Face != face.Client || diag.Listeners[1].Address != f.address {
		t.Fatalf("listeners = %s", encoded)
	}
	for _, route := range diag.Routes["admin"] {
		if strings.HasPrefix(route.Pattern, "GET /oauth") {
			t.Fatal("OAuth UI still on admin face")
		}
	}
	if status, result, _ := f.do(t, http.MethodPost, "/api/logout", []byte(`{}`), cookie, nil); status != http.StatusOK || result.Err != nil {
		t.Fatalf("logout = %d %+v", status, result.Err)
	}
	if status, _, _ := f.do(t, http.MethodGet, "/api/session", nil, cookie, nil); status != http.StatusUnauthorized {
		t.Fatal("revoked session still valid", status)
	}
}

func TestClientFaceRejectsForeignHost(t *testing.T) {
	f := setupClientFace(t)
	cookie := f.login(t)
	request, _ := http.NewRequest(http.MethodGet, "http://"+f.address+"/api/session", nil)
	request.Host = "evil.test"
	request.AddCookie(cookie)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMisdirectedRequest {
		t.Fatal("foreign Host accepted", response.StatusCode)
	}
}

func TestClientFaceEventsResumeAndReset(t *testing.T) {
	f := setupClientFace(t)
	cookie := f.login(t)
	db, err := sql.Open("sqlite", filepath.Join(f.home, "state", "unimi.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	emit := func(id, resource string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO outbox(id,type,node,resource,seq,op,at,data,signature,resource_version) VALUES(?,?,?,?,?,NULL,?,?,?,?)`, id, "work.state.changed", "node_client", resource, 1, time.Now().UnixMilli(), `{"content":"never sent"}`, `{}`, "1"); err != nil {
			t.Fatal(err)
		}
	}
	open := func(lastEventID string) (*bufio.Reader, func()) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+f.address+"/api/events", nil)
		request.AddCookie(cookie)
		if lastEventID != "" {
			request.Header.Set("Last-Event-ID", lastEventID)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK || response.Header.Get("X-Accel-Buffering") != "no" {
			t.Fatalf("events status = %d headers = %v", response.StatusCode, response.Header)
		}
		return bufio.NewReader(response.Body), func() { cancel(); response.Body.Close() }
	}
	// next 读到下一条消息，返回 id、event 与 data。
	next := func(reader *bufio.Reader) (string, string, string) {
		t.Helper()
		var id, typ, data string
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimRight(line, "\n")
				switch {
				case line == "" && (id != "" || data != ""):
					return
				case strings.HasPrefix(line, "id: "):
					id = line[4:]
				case strings.HasPrefix(line, "event: "):
					typ = line[7:]
				case strings.HasPrefix(line, "data: "):
					data = line[6:]
				}
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("no SSE message")
		}
		return id, typ, data
	}
	reader, closeStream := open("")
	readyID, typ, _ := next(reader)
	if typ != "stream.ready" {
		t.Fatalf("first event = %q", typ)
	}
	emit("ev_client_a", "work_a")
	id, typ, data := next(reader)
	if typ != "" || !strings.Contains(data, `"resource":"work_a"`) || strings.Contains(data, "never sent") || id == readyID {
		t.Fatalf("change = %q %q %q", id, typ, data)
	}
	closeStream()
	emit("ev_client_b", "work_b")
	reader, closeStream = open(id)
	if _, typ, _ := next(reader); typ != "stream.ready" {
		t.Fatalf("resume first = %q", typ)
	}
	if _, _, data := next(reader); !strings.Contains(data, `"resource":"work_b"`) {
		t.Fatalf("resume missed event: %q", data)
	}
	closeStream()
	reader, closeStream = open("999999")
	if _, typ, _ := next(reader); typ != "stream.reset" {
		t.Fatalf("stale cursor first = %q", typ)
	}
	// 事件流开着时停止服务：Shutdown 不能被长连接拖住。
	f.stop()
	closeStream()
}
