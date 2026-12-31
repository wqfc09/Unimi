package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type chatAcceptanceClient struct {
	id, label, redirect, secret, version string
	resourceParameter                    bool
	review                               []string
}

type chatAcceptanceToken struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Error   string `json:"error"`
}

type chatAcceptance struct {
	base   string
	http   *http.Client
	cookie *http.Cookie
}

func TestChatMCPViaOAuthOverConfiguredClientFace(t *testing.T) {
	// 使用本机正式客户端面与独立的客户端注册。回调只检查重定向，绝不向外访问。
	root, err := os.MkdirTemp("/tmp", "unimi-chat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home := filepath.Join(root, "h")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	address := pairingAddress(t)
	// 模拟反代终结 HTTPS，保留外部 Host，检验发现地址、授权回调与会话。
	upstream, err := url.Parse("http://" + address)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	transport := &http.Transport{Proxy: nil}
	proxy.Transport = transport
	t.Cleanup(transport.CloseIdleConnections)
	edge := httptest.NewTLSServer(proxy)
	t.Cleanup(edge.Close)
	// TLS 证书覆盖 example.com，连接仍只到本机。公网域名与回环 Host 的 SDK 行为不同。
	base := "https://unimi.example.com"
	edge.Client().Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, edge.Listener.Addr().String())
	}
	clients := []chatAcceptanceClient{
		{id: "chatgpt-test", label: "ChatGPT protocol test", redirect: base + "/test/callback/chatgpt", secret: chatRandom(t), version: "2026-07-28", resourceParameter: true},
		{id: "gemini-test", label: "Gemini protocol test", redirect: base + "/test/callback/gemini", version: "2025-11-25"},
		{id: "openai-shared", label: "Unimi shared plugin", redirect: base + "/connector/oauth/test", secret: chatRandom(t), version: "2026-07-28", resourceParameter: true},
	}
	config := fmt.Sprintf("[node]\nid=\"node_chat_mcp\"\nprofile=\"minimal\"\nlisten=\"unix\"\n[listen]\npeer=\"\"\nclient=%q\npublic_url=%q\n", address, base)
	config += `
[plugins]
enabled=["files","cloud-env"]
[[plugin.cloud-env.bindings]]
id="shared"
adapter="openai"
client="oauth:openai-shared"
node="node_remote"
workspace="ws_demo"
`
	// 用虚构的应用路径模拟 Gemini 网页注册。HTTP 客户端禁止跟随外部回调。
	var redirects []string
	for _, prefix := range []string{"r", "a"} {
		for _, suffix := range []string{"", "-sandbox", "-test"} {
			redirects = append(redirects, "https://oauth-redirect"+suffix+".googleusercontent.com/"+prefix+"/user_bound_custom-mcp-fixture-unimi")
		}
	}
	config += "\n[[mcp_clients]]\nid=\"gemini\"\nallow_registration=true\n"
	for _, current := range clients {
		config += fmt.Sprintf("\n[[mcp_clients]]\nid=%q\nlabel=%q\nredirect_uris=[%q]\n", current.id, current.label, current.redirect)
		if current.secret != "" {
			config += fmt.Sprintf("secret_sha256=%q\n", fmt.Sprintf("%x", sha256.Sum256([]byte(current.secret))))
		}
		if current.id == "gemini-test" {
			config += "allow_registration=true\n"
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	stop := nodeEntryService(t, home, "node_chat_mcp", workspace, ServeOptions{})
	client := edge.Client()
	client.Timeout = 10 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	fixture := chatAcceptance{base: base, http: client, cookie: loginThroughClient(t, home, base, client)}
	if !fixture.cookie.Secure {
		t.Fatal("HTTPS 登录未设置 Secure Cookie")
	}

	issued := make([]chatAcceptanceToken, len(clients))
	for i, current := range clients {
		t.Run(current.id, func(t *testing.T) {
			fixture.discover(t)
			code, verifier := fixture.consent(t, current, i == 0)
			form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {current.redirect}, "code_verifier": {verifier}}
			if current.resourceParameter {
				form.Set("resource", fixture.base+"/mcp")
			}
			wrong := maps.Clone(form)
			wrong.Set("resource", fixture.base+"/other")
			status, token := fixture.token(t, current, wrong)
			if status < 400 || token.Error == "" || token.Access != "" {
				t.Fatalf("a different resource was accepted (HTTP %d, error %q)", status, token.Error)
			}
			status, issued[i] = fixture.token(t, current, form)
			requireChatToken(t, status, issued[i])
			if status, replay := fixture.token(t, current, form); status < 400 || replay.Error == "" || replay.Access != "" {
				t.Fatalf("used code was accepted again (HTTP %d, error %q)", status, replay.Error)
			}
			fixture.callSDK(t, current, issued[i].Access)
			if current.id == "openai-shared" {
				revoke := fixture.request(t, http.MethodPost, "/oauth/revoke", current, url.Values{"token": {issued[i].Refresh}, "token_type_hint": {"refresh_token"}}, false)
				revoke.Body.Close()
				if revoke.StatusCode != http.StatusOK {
					t.Fatal("shared plugin revocation", revoke.StatusCode)
				}
			}
		})
	}
	if issued[0].Access == "" || issued[1].Access == "" {
		t.Fatal("both test clients must complete the protocol before lifecycle checks")
	}
	if issued[0].Access == issued[1].Access || issued[0].Refresh == issued[1].Refresh {
		t.Fatal("test clients received the same OAuth credentials")
	}

	stop()
	stop = nodeEntryService(t, home, "node_chat_mcp", workspace, ServeOptions{})
	fixture.callSDK(t, clients[0], issued[0].Access)
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {issued[0].Refresh}, "resource": {base + "/mcp"}}
	if status, wrongClient := fixture.token(t, clients[1], refresh); status < 400 || wrongClient.Error == "" || wrongClient.Access != "" {
		t.Fatalf("the second client used the first client's refresh token (HTTP %d, error %q)", status, wrongClient.Error)
	}
	status, rotated := fixture.token(t, clients[0], refresh)
	requireChatToken(t, status, rotated)
	if rotated.Access == issued[0].Access || rotated.Refresh == issued[0].Refresh {
		t.Fatal("refresh failed to rotate credentials")
	}
	fixture.callSDK(t, clients[0], rotated.Access)
	if status, replay := fixture.token(t, clients[0], refresh); status < 400 || replay.Error == "" || replay.Access != "" {
		t.Fatalf("rotated refresh token was accepted again (HTTP %d, error %q)", status, replay.Error)
	}
	// 先撤销仍有效的第二套 token，避免复用检测本身已撤销过轮换链而得出假阳性。
	for _, entry := range []struct{ token, hint string }{{issued[1].Access, "access_token"}, {issued[1].Refresh, "refresh_token"}} {
		response := fixture.request(t, http.MethodPost, "/oauth/revoke", clients[1], url.Values{"token": {entry.token}, "token_type_hint": {entry.hint}}, false)
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("revocation failed (HTTP %d)", response.StatusCode)
		}
	}
	request, err := http.NewRequest(http.MethodPost, base+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+issued[1].Access)
	response, err := fixture.http.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked MCP bearer was accepted (HTTP %d)", response.StatusCode)
	}
	status, revoked := fixture.token(t, clients[1], url.Values{"grant_type": {"refresh_token"}, "refresh_token": {issued[1].Refresh}})
	if status < 400 || revoked.Error == "" || revoked.Access != "" {
		t.Fatalf("revoked refresh token was accepted (HTTP %d, error %q)", status, revoked.Error)
	}
	t.Run("registered callback template", func(t *testing.T) {
		current := fixture.register(t, clients[1])
		code, verifier := fixture.consent(t, current, false)
		status, token := fixture.token(t, current, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {current.redirect}, "code_verifier": {verifier}})
		requireChatToken(t, status, token)
		fixture.callSDK(t, current, token.Access)
		req, _ := http.NewRequest(http.MethodGet, base+"/api/oauth/grants", nil)
		req.AddCookie(fixture.cookie)
		listing, err := fixture.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var data struct {
			Grants []struct {
				ID string `json:"id"`
			} `json:"grants"`
		}
		decodeErr := json.NewDecoder(listing.Body).Decode(&data)
		listing.Body.Close()
		if listing.StatusCode != http.StatusOK || decodeErr != nil || len(data.Grants) != 1 {
			t.Fatalf("browser grant list: %d, %d grants, %v", listing.StatusCode, len(data.Grants), decodeErr)
		}
		payload, _ := json.Marshal(map[string]string{"id": data.Grants[0].ID})
		req, _ = http.NewRequest(http.MethodPost, base+"/api/oauth/grants/revoke", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", base)
		req.AddCookie(fixture.cookie)
		revoked, err := fixture.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		revoked.Body.Close()
		if revoked.StatusCode != http.StatusNoContent {
			t.Fatalf("browser revoke returned %d", revoked.StatusCode)
		}
		status, _ = fixture.token(t, current, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token.Refresh}})
		if status < 400 {
			t.Fatal("revoked browser grant still refreshed")
		}
	})
	t.Run("Gemini web", func(t *testing.T) {
		payload, err := json.Marshal(map[string]any{
			"client_name": "Google", "redirect_uris": redirects, "response_types": []string{"code"},
			"grant_types": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_method": "client_secret_post",
		})
		if err != nil {
			t.Fatal(err)
		}
		response, err := fixture.http.Post(base+"/oauth/register", "application/json", strings.NewReader(string(payload)))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var registered struct {
			ID     string `json:"client_id"`
			Secret string `json:"client_secret"`
			Error  string `json:"error"`
		}
		if err := json.NewDecoder(response.Body).Decode(&registered); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusCreated || registered.ID == "" || registered.Secret == "" {
			t.Fatalf("Gemini registration HTTP %d: %s", response.StatusCode, registered.Error)
		}
		current := chatAcceptanceClient{id: registered.ID, review: redirects, label: registered.ID, redirect: redirects[0], version: "2025-11-25"}
		code, verifier := fixture.consent(t, current, false)
		status, token := fixture.token(t, current, url.Values{"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {current.redirect}, "code_verifier": {verifier}, "client_secret": {registered.Secret}})
		requireChatToken(t, status, token)
		stop()
		nodeEntryService(t, home, "node_chat_mcp", workspace, ServeOptions{})
		status, refreshed := fixture.token(t, current, url.Values{"grant_type": {"refresh_token"},
			"refresh_token": {token.Refresh}, "client_secret": {registered.Secret}})
		requireChatToken(t, status, refreshed)
		fixture.callSDK(t, current, refreshed.Access)
		db, err := sql.Open("sqlite", filepath.Join(home, "state", "unimi.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var entry string
		if err := db.QueryRow("SELECT entry FROM op_log WHERE name='hub.overview' ORDER BY rowid DESC LIMIT 1").Scan(&entry); err != nil || entry != "mcp" {
			t.Fatalf("hub.overview 来源 = %q, %v", entry, err)
		}
	})
}

func (f chatAcceptance) register(t *testing.T, allowed chatAcceptanceClient) chatAcceptanceClient {
	t.Helper()
	var meta struct {
		Endpoint string `json:"registration_endpoint"`
	}
	f.metadata(t, "/.well-known/oauth-authorization-server", &meta)
	path, ok := strings.CutPrefix(meta.Endpoint, f.base)
	if !ok || !strings.HasPrefix(path, "/") {
		t.Fatal("authorization-server metadata omitted a same-origin registration endpoint")
	}
	const label = "Dynamic protocol test client"
	register := func(redirect string) (int, string) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"redirect_uris": []string{redirect}, "client_name": label, "token_endpoint_auth_method": "none"})
		if err != nil {
			t.Fatal(err)
		}
		response, err := f.http.Post(f.base+path, "application/json", strings.NewReader(string(payload)))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var registration struct {
			ID string `json:"client_id"`
		}
		if err := json.NewDecoder(response.Body).Decode(&registration); err != nil {
			t.Fatalf("registration endpoint did not return OAuth JSON (HTTP %d)", response.StatusCode)
		}
		return response.StatusCode, registration.ID
	}
	if status, id := register(allowed.redirect + "/other"); status < 400 || id != "" {
		t.Fatalf("unregistered redirect URI was accepted (HTTP %d)", status)
	}
	status, id := register(allowed.redirect)
	if status != http.StatusCreated || id == "" || id == allowed.id {
		t.Fatalf("allowed dynamic registration did not create a distinct client (HTTP %d)", status)
	}
	allowed.id = id
	// 动态客户端目前在同意页以新登记的 ID 标识。
	allowed.label = id
	return allowed
}

func (f chatAcceptance) discover(t *testing.T) {
	t.Helper()
	const protectedPath = "/.well-known/oauth-protected-resource/mcp"
	challenge := f.request(t, http.MethodPost, "/mcp", chatAcceptanceClient{}, nil, false)
	challenge.Body.Close()
	if challenge.StatusCode != http.StatusUnauthorized || !strings.Contains(challenge.Header.Get("WWW-Authenticate"), `resource_metadata="`+f.base+protectedPath+`"`) {
		t.Fatalf("MCP challenge omitted protected-resource metadata (HTTP %d)", challenge.StatusCode)
	}
	var protected struct {
		Resource string   `json:"resource"`
		Issuers  []string `json:"authorization_servers"`
	}
	f.metadata(t, protectedPath, &protected)
	if protected.Resource != f.base+"/mcp" || !slices.Equal(protected.Issuers, []string{f.base}) {
		t.Fatalf("unexpected protected-resource metadata: %+v", protected)
	}
	var issuer struct {
		Issuer        string   `json:"issuer"`
		Authorization string   `json:"authorization_endpoint"`
		Token         string   `json:"token_endpoint"`
		Revocation    string   `json:"revocation_endpoint"`
		PKCE          []string `json:"code_challenge_methods_supported"`
	}
	f.metadata(t, "/.well-known/oauth-authorization-server", &issuer)
	if issuer.Issuer != f.base || issuer.Authorization != f.base+"/oauth/authorize" || issuer.Token != f.base+"/oauth/token" || issuer.Revocation != f.base+"/oauth/revoke" || !slices.Contains(issuer.PKCE, "S256") {
		t.Fatalf("unexpected authorization-server metadata: %+v", issuer)
	}
}

func (f chatAcceptance) metadata(t *testing.T, path string, destination any) {
	t.Helper()
	response := f.request(t, http.MethodGet, path, chatAcceptanceClient{}, nil, false)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned HTTP %d", path, response.StatusCode)
	}
	if err := json.NewDecoder(response.Body).Decode(destination); err != nil {
		t.Fatal(err)
	}
}

func (f chatAcceptance) consent(t *testing.T, current chatAcceptanceClient, checkDeny bool) (string, string) {
	t.Helper()
	verifier, state := chatRandom(t), chatRandom(t)
	sum := sha256.Sum256([]byte(verifier))
	query := url.Values{"client_id": {current.id}, "redirect_uri": {current.redirect}, "response_type": {"code"},
		"scope": {"mcp offline_access"}, "state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	if current.resourceParameter {
		query.Set("resource", f.base+"/mcp")
	}
	path := "/oauth/authorize?" + query.Encode()
	if current.review != nil {
		page := f.request(t, http.MethodGet, path, chatAcceptanceClient{}, nil, false)
		body, err := io.ReadAll(page.Body)
		page.Body.Close()
		if page.Header.Get("Referrer-Policy") != "same-origin" {
			t.Fatal("登记表单必须保留同源 Origin")
		}
		if err != nil || page.StatusCode != 200 || !strings.Contains(string(body), "批准登记并继续") {
			t.Fatalf("review page HTTP %d: %v", page.StatusCode, err)
		}
		for _, uri := range current.review {
			if !strings.Contains(string(body), uri) {
				t.Fatal("missing callback on review page")
			}
		}
		for _, step := range []struct {
			decision string
			owner    bool
			status   int
		}{
			{"register", false, 403}, {"allow", true, 400}, {"register", true, 303},
		} {
			r := f.request(t, http.MethodPost, path, chatAcceptanceClient{}, url.Values{"decision": {step.decision}}, step.owner)
			r.Body.Close()
			if r.StatusCode != step.status {
				t.Fatalf("%s HTTP %d, want %d", step.decision, r.StatusCode, step.status)
			}
			if step.status == 303 && r.Header.Get("Location") != path {
				t.Fatal("review did not return to consent")
			}
		}
	}
	page := f.request(t, http.MethodGet, path, chatAcceptanceClient{}, nil, true)
	if page.Header.Get("Referrer-Policy") != "same-origin" {
		t.Fatal("授权表单必须保留同源 Origin")
	}
	content, err := io.ReadAll(io.LimitReader(page.Body, 1<<20))
	page.Body.Close()
	if err != nil || page.StatusCode != http.StatusOK || !strings.Contains(string(content), current.label) || !strings.Contains(string(content), "<form") {
		t.Fatalf("consent page did not show the registered client and form (HTTP %d): %v", page.StatusCode, err)
	}
	decision := func(choice string) url.Values {
		t.Helper()
		response := f.request(t, http.MethodPost, path, chatAcceptanceClient{}, url.Values{"decision": {choice}}, true)
		defer response.Body.Close()
		address := response.Header.Get("Location")
		if current.review != nil {
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || response.Header.Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("Google 回调页未正常返回")
			}
			_, rest, found := strings.Cut(string(body), `content="0;url=`)
			escaped, _, closed := strings.Cut(rest, `"`)
			if !found || !closed || !strings.Contains(string(body), `href="`+escaped+`"`) {
				t.Fatal("自动跳转与手动返回地址不一致")
			}
			address = html.UnescapeString(escaped)
		} else if response.StatusCode != http.StatusSeeOther {
			t.Fatalf("unexpected redirect status %d", response.StatusCode)
		}
		location, err := url.Parse(address)
		if err != nil {
			t.Fatalf("consent decision %q did not redirect (HTTP %d): %v", choice, response.StatusCode, err)
		}
		values := location.Query()
		location.RawQuery = ""
		if location.String() != current.redirect || values.Get("state") != state || values.Get("iss") != f.base {
			t.Fatalf("consent decision %q returned the wrong redirect, state or issuer", choice)
		}
		return values
	}
	if checkDeny {
		if returned := decision("deny"); returned.Get("error") != "access_denied" || returned.Get("code") != "" {
			t.Fatal("denied consent did not produce access_denied")
		}
	}
	if returned := decision("allow"); returned.Get("error") == "" && returned.Get("code") != "" {
		return returned.Get("code"), verifier
	}
	t.Fatal("approved consent did not issue an authorization code")
	return "", ""
}

func (f chatAcceptance) token(t *testing.T, current chatAcceptanceClient, form url.Values) (int, chatAcceptanceToken) {
	t.Helper()
	response := f.request(t, http.MethodPost, "/oauth/token", current, form, false)
	defer response.Body.Close()
	var token chatAcceptanceToken
	if err := json.NewDecoder(response.Body).Decode(&token); err != nil {
		t.Fatalf("token endpoint did not return OAuth JSON (HTTP %d): %v", response.StatusCode, err)
	}
	return response.StatusCode, token
}

func (f chatAcceptance) request(t *testing.T, method, path string, current chatAcceptanceClient, form url.Values, browser bool) *http.Response {
	t.Helper()
	var body io.Reader
	if form != nil {
		if current.id != "" && current.secret == "" {
			form = maps.Clone(form)
			form.Set("client_id", current.id)
		}
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequest(method, f.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if current.secret != "" {
		request.SetBasicAuth(current.id, current.secret)
	}
	if browser {
		request.AddCookie(f.cookie)
		if method == http.MethodPost {
			request.Header.Set("Origin", f.base)
			request.Header.Set("Sec-Fetch-Site", "same-origin")
		}
	}
	response, err := f.http.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (f chatAcceptance) callSDK(t *testing.T, current chatAcceptanceClient, access string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: current.id, Version: "1"}, nil)
	if err := mcp.AddSendingCustomMethod[*mcp.ListResourcesParams, *skillListResult](client, "skills/list"); err != nil {
		t.Fatal(err)
	}
	if err := mcp.AddSendingCustomMethod[*mcp.ReadResourceParams, *skillGetResult](client, "skills/get"); err != nil {
		t.Fatal(err)
	}
	transport := &mcpKeyTransport{key: access, base: f.http.Transport}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.base + "/mcp", HTTPClient: &http.Client{Transport: transport, Timeout: 10 * time.Second}, DisableStandaloneSSE: true, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: current.version})
	if err != nil {
		t.Fatal("official MCP client initialize", err)
	}
	defer session.Close()
	if initialized := session.InitializeResult(); initialized == nil || initialized.ServerInfo == nil || initialized.ServerInfo.Title != "Unimi" || initialized.ProtocolVersion != current.version || initialized.Capabilities == nil || initialized.Capabilities.Tools == nil {
		t.Fatal("MCP initialize did not negotiate the requested version and tool capability")
	}
	if current.id == "openai-shared" {
		if !strings.Contains(session.InitializeResult().Instructions, "work_status") {
			t.Fatal("missing shared plugin instructions")
		}
		tools, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var readOnly bool
		for _, tool := range tools.Tools {
			switch tool.Name {
			case "env_context":
				readOnly = tool.Meta["securitySchemes"] != nil && tool.Annotations != nil && tool.Annotations.ReadOnlyHint
			case "env_inspect", "env_admin_cancel", "env_set", "hub_overview":
				t.Fatal("unexpected tool on bound connection", tool.Name)
			}
		}
		result := requireMCPResult(t, mcpCall(t, session, "env_context", map[string]any{}))
		bindings := result.Data.(map[string]any)["bindings"].([]any)
		if !readOnly || len(bindings) != 1 || bindings[0].(map[string]any)["adapter"] != "openai" {
			t.Fatal("unexpected OAuth profile", bindings)
		}
		return
	}
	if current.review != nil || current.version == "2026-07-28" {
		checkSkillDiscovery(t, ctx, session)
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal("official MCP client list tools", err)
	}
	if !slices.ContainsFunc(tools.Tools, func(tool *mcp.Tool) bool {
		return tool.Name == "hub_overview" && tool.Meta["securitySchemes"] != nil && tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	}) {
		t.Fatal("MCP catalog omitted the read-only OAuth tool")
	}
	result := requireMCPResult(t, mcpCall(t, session, "hub_overview", map[string]any{}))
	data, _ := result.Data.(map[string]any)
	principal, _ := data["principal"].(string)
	if data["node"] != "node_chat_mcp" || principal == "" || result.Op == "" {
		t.Fatal("MCP tool did not return an authenticated local-node result")
	}
}

func chatRandom(t *testing.T) string {
	t.Helper()
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(key[:])
}

func requireChatToken(t *testing.T, status int, token chatAcceptanceToken) {
	t.Helper()
	if status != http.StatusOK || token.Error != "" || token.Access == "" || token.Refresh == "" || !strings.EqualFold(token.Type, "Bearer") || token.Expires <= 0 {
		t.Fatalf("token response omitted valid credentials (HTTP %d, error %q)", status, token.Error)
	}
}
