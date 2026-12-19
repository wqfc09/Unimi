package sandbox

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

func TestLinuxEgressPolicyAndPlan(t *testing.T) {
	dir := t.TempDir()
	spec := role.Spec{View: role.View{ReadWrite: []string{dir}, Workdir: dir}, Network: role.NetSpec{Policy: "public_no_lan", Allow: []string{"Example.COM.:443", "[::ffff:127.0.0.1]:80"}}}
	policy, err := linuxEgressPolicy(spec.Network, nil)
	if err != nil || len(policy.Allow) != 2 || policy.Allow[0].Host != "example.com" || policy.Allow[1].Host != "127.0.0.1" {
		t.Fatalf("exact endpoint parsing: %+v %v", policy, err)
	}
	if err := validateLinuxSupervisorSpec(spec); err != nil {
		t.Fatal(err)
	}
	plan, err := planBubblewrap(spec, spec.View)
	if err != nil || !strings.Contains(strings.Join(plan.Args, " "), "--unshare-net") {
		t.Fatalf("missing private network: %+v %v", plan, err)
	}
	if _, err := PlanBubblewrap(spec); err == nil {
		t.Fatal("public planner accepted a proxy policy without supervisor")
	}
	if _, err := SeatbeltProfile(spec); err == nil {
		t.Fatal("Seatbelt accepted unsupported proxy enforcement")
	}
	for _, entry := range []string{"https://nas.local:443", "nas.local", "*.local:80", "10.0.0.0/8:80", "[nas.local]:80", "host:+80", "host:0", "host:65536", "host:80 ", "[fe80::1%eth0]:80"} {
		if _, err := linuxEgressPolicy(role.NetSpec{Policy: "public_no_lan", Allow: []string{entry}}, nil); err == nil {
			t.Errorf("invalid Allow accepted: %q", entry)
		}
	}
	for _, network := range []role.NetSpec{{Policy: "open"}, {Policy: "none", Allow: []string{"host:80"}}, {Policy: "public_no_lan", Proxy: "127.0.0.1:1234"}, {Policy: "unimi_only", Allow: []string{"host:80"}}} {
		if _, err := linuxEgressPolicy(network, nil); err == nil {
			t.Errorf("unsupported policy accepted: %+v", network)
		}
	}
	env := linuxEgressEnvironment(map[string]string{"NO_PROXY": "*", "no_proxy": "*", "ALL_PROXY": "external", "HTTP_PROXY": "external", linuxRuntimeTokenEnv: "fake-runtime-token", "KEEP": "value"}, "127.0.0.1:1234")
	values := map[string]string{}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		values[key] = value
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if values[key] != "http://127.0.0.1:1234" {
			t.Errorf("proxy environment missing %s", key)
		}
	}
	if _, ok := values["NO_PROXY"]; ok {
		t.Error("NO_PROXY survived")
	}
	if _, ok := values["no_proxy"]; ok {
		t.Error("no_proxy survived")
	}
	if _, ok := values["ALL_PROXY"]; ok {
		t.Error("ALL_PROXY survived")
	}
	if values[linuxRuntimeTokenEnv] != "fake-runtime-token" || values["KEEP"] != "value" {
		t.Error("non-proxy environment was changed")
	}
}

func TestLinuxEgressPrivateUnixRelay(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("egress-ok")) }))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)
	endpoint, err := egress.ParseEndpoint(targetURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"default-deny", "allow", "unimi-deny", "unimi-allow"} {
		t.Run(scenario, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "unimi-egress-unit-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			network := role.NetSpec{Policy: "public_no_lan"}
			var unimi []egress.Endpoint
			expected := 403
			switch scenario {
			case "allow":
				network.Allow = []string{targetURL.Host}
				expected = 200
			case "unimi-deny":
				network.Policy = "unimi_only"
			case "unimi-allow":
				network.Policy = "unimi_only"
				unimi = []egress.Endpoint{endpoint}
				expected = 200
			}
			channel, err := newLinuxEgressChannel(dir, network, unimi)
			if err != nil {
				t.Fatal(err)
			}
			defer channel.close()
			info, err := os.Stat(channel.socket)
			if err != nil || info.Mode().Perm() != 0600 || info.Mode()&os.ModeSocket == 0 {
				t.Fatalf("private proxy socket: %v %v", info, err)
			}
			mounts, err := channel.mounts("/trusted/helper")
			if err != nil || len(mounts) != 6 || mounts[1] != channel.socket || mounts[2] != linuxEgressSocket {
				t.Fatalf("unexpected mounts: %v %v", mounts, err)
			}
			relay, err := newLinuxEgressRelay(channel.socket)
			if err != nil {
				t.Fatal(err)
			}
			defer relay.close()
			proxyURL, _ := url.Parse("http://" + relay.listener.Addr().String())
			transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			response, err := client.Get(target.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != expected || expected == 200 && string(body) != "egress-ok" {
				t.Fatalf("relay response: %d %q %v", response.StatusCode, body, err)
			}
			if expected != 200 {
				return
			}
			conn, err := net.DialTimeout("tcp", relay.listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetURL.Host, targetURL.Host)
			connected, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			if err != nil || connected.StatusCode != 200 {
				t.Fatalf("CONNECT relay: %v %v", connected, err)
			}
			relay.close()
			if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("relay Close left a connection: %v", err)
			}
			channel.close()
			if _, err := os.Stat(channel.socket); !os.IsNotExist(err) {
				t.Fatalf("proxy socket survived Close: %v", err)
			}
		})
	}
	config, err := linuxEgressPolicy(role.NetSpec{Policy: "none"}, nil)
	if err != nil || config.Policy != "none" {
		t.Fatal(err)
	}
	if _, err := egress.New(egress.Config{Policy: "unimi_only", UnimiEndpoints: []egress.Endpoint{{Host: "http://wrong", Port: 80}}}); err == nil {
		t.Error("invalid internal endpoint accepted")
	}
}
