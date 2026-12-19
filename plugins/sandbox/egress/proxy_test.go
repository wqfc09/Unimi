package egress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type lookupFunc func(context.Context, string, string) ([]netip.Addr, error)

func (f lookupFunc) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func endpoint(t *testing.T, authority string) Endpoint {
	t.Helper()
	ep, err := parseAuthority(authority, 0)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func startProxy(t *testing.T, p *Proxy) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, listener) }()
	t.Cleanup(func() { cancel(); p.Close() })
	return listener.Addr().String(), cancel, done
}

func TestPolicyAndAuthority(t *testing.T) {
	for _, text := range []string{"0.1.2.3", "10.1.2.3", "100.100.100.100", "127.0.0.1", "169.254.169.254", "172.16.0.1", "192.0.0.9", "192.0.2.1", "192.88.99.1", "192.168.1.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "255.255.255.255", "::1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "fc00::1", "fe80::1", "ff02::1", "2001::1", "2001:db8::1", "2002:7f00:1::", "3fff::1"} {
		if publicIP(netip.MustParseAddr(text)) {
			t.Errorf("special address allowed: %s", text)
		}
	}
	for _, text := range []string{"8.8.8.8", "::ffff:8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(text)) {
			t.Errorf("public address denied: %s", text)
		}
	}
	for _, text := range []string{"user@host:80", "host:0", "host:+80", "host:65536", "host:80/path", "[127.0.0.1]:80", "[fe80::1%lo0]:80", "::1:80", "bad_host:80", "host:80#x", "https://host:80"} {
		if _, err := parseAuthority(text, 80); err == nil {
			t.Errorf("invalid authority accepted: %s", text)
		}
	}
	config := Config{Policy: "public_no_lan", Allow: []Endpoint{{Host: "Example.COM.", Port: 80}}}
	p, err := makePolicy(config)
	if err != nil {
		t.Fatal(err)
	}
	r := lookupFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("::ffff:127.0.0.1")}, nil
	})
	if _, err = p.resolve(context.Background(), r, Endpoint{"other.example", 80}); err != errDenied {
		t.Fatalf("mixed DNS answers: %v", err)
	}
	if _, err = p.resolve(context.Background(), r, Endpoint{"example.com", 80}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"none", "unimi_only"} {
		policy, err := makePolicy(Config{Policy: kind})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = policy.resolve(context.Background(), r, Endpoint{"example.com", 80}); err != errDenied {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestHTTPAndConnect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("X-Hop") != "" {
			t.Error("proxy credentials or hop header reached upstream")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.URL.Path == "/trailers" {
			if r.Trailer.Get("Digest") != "request-digest" {
				t.Errorf("request Digest trailer: %q", r.Trailer.Get("Digest"))
			}
			if r.Trailer.Get("Proxy-Authorization") != "" || r.Trailer.Get("X-Hop") != "" {
				t.Error("filtered request trailer reached upstream")
			}
			w.Header().Set("Trailer", "Digest, Proxy-Authorization, Keep-Alive")
			w.Header().Set("Connection", "Keep-Alive")
			w.Write([]byte("echo:" + string(body)))
			w.Header().Set("Digest", "response-digest")
			w.Header().Set("Proxy-Authorization", "drop")
			w.Header().Set("Keep-Alive", "drop")
			return
		}
		w.Write([]byte("echo:" + string(body)))
	}))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)
	ep := endpoint(t, targetURL.Host)
	for _, config := range []Config{{Policy: "public_no_lan"}, {Policy: "none"}, {Policy: "public_no_lan", Allow: []Endpoint{ep}}, {Policy: "unimi_only", UnimiEndpoints: []Endpoint{ep}}} {
		t.Run(config.Policy+strconv.Itoa(len(config.Allow)+len(config.UnimiEndpoints)), func(t *testing.T) {
			p, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			addr, _, _ := startProxy(t, p)
			proxyURL, _ := url.Parse("http://" + addr)
			transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			req, _ := http.NewRequest(http.MethodPost, target.URL+"/path", strings.NewReader("payload"))
			req.Header.Set("Proxy-Authorization", "Basic secret")
			req.Header.Set("Connection", "X-Hop")
			req.Header.Set("X-Hop", "remove")
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			allowed := len(config.Allow)+len(config.UnimiEndpoints) > 0
			if !allowed {
				if response.StatusCode != 403 {
					t.Fatalf("deny status %d", response.StatusCode)
				}
				return
			}
			if response.StatusCode != 200 || string(body) != "echo:payload" {
				t.Fatalf("HTTP status/body: %d %q", response.StatusCode, body)
			}
			trailerRequest, _ := http.NewRequest(http.MethodPost, target.URL+"/trailers", strings.NewReader("payload"))
			trailerRequest.ContentLength = -1
			trailerRequest.Header.Set("Connection", "X-Hop")
			trailerRequest.Trailer = http.Header{"Digest": {"request-digest"}, "Proxy-Authorization": {"drop"}, "X-Hop": {"drop"}}
			trailerResponse, err := client.Do(trailerRequest)
			if err != nil {
				t.Fatal(err)
			}
			trailerPayload, err := io.ReadAll(trailerResponse.Body)
			trailerResponse.Body.Close()
			if err != nil || string(trailerPayload) != "echo:payload" || trailerResponse.Trailer.Get("Digest") != "response-digest" {
				t.Fatalf("response trailer: body=%q digest=%q err=%v", trailerPayload, trailerResponse.Trailer.Get("Digest"), err)
			}
			if _, ok := trailerResponse.Trailer["Proxy-Authorization"]; ok {
				t.Error("proxy credential trailer reached downstream")
			}
			if _, ok := trailerResponse.Trailer["Keep-Alive"]; ok {
				t.Error("hop trailer reached downstream")
			}
			for _, requestTarget := range []string{"http://user:password@" + targetURL.Host + "/", "https://" + targetURL.Host + "/", "/relative"} {
				invalid, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				invalid.SetDeadline(time.Now().Add(3 * time.Second))
				fmt.Fprintf(invalid, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", requestTarget, targetURL.Host)
				rejected, err := http.ReadResponse(bufio.NewReader(invalid), &http.Request{Method: http.MethodGet})
				if err != nil {
					invalid.Close()
					t.Fatal(err)
				}
				rejected.Body.Close()
				invalid.Close()
				if rejected.StatusCode != 400 {
					t.Errorf("invalid request target accepted: %q status %d", requestTarget, rejected.StatusCode)
				}
			}
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\nGET /tunnel HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", targetURL.Host, targetURL.Host, targetURL.Host)
			reader := bufio.NewReader(conn)
			connected, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
			if err != nil {
				t.Fatal(err)
			}
			if connected.StatusCode != 200 {
				t.Fatalf("CONNECT status %d", connected.StatusCode)
			}
			tunneled, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
			if err != nil {
				t.Fatal(err)
			}
			body, err = io.ReadAll(tunneled.Body)
			tunneled.Body.Close()
			if err != nil || string(body) != "echo:" {
				t.Fatalf("tunnel body: %q %v", body, err)
			}
		})
	}
}

func TestPinnedDNSAndClose(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("pinned")) }))
	defer target.Close()
	targetURL, _ := url.Parse(target.URL)
	var mu sync.Mutex
	lookups := 0
	r := lookupFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		if lookups == 1 {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})
	d := dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "8.8.8.8:80" {
			t.Errorf("unpinned target %q", addr)
			return nil, fmt.Errorf("unexpected target")
		}
		return (&net.Dialer{}).DialContext(ctx, network, targetURL.Host)
	})
	p, err := newProxy(Config{Policy: "public_no_lan"}, r, d)
	if err != nil {
		t.Fatal(err)
	}
	addr, _, _ := startProxy(t, p)
	proxyURL, _ := url.Parse("http://" + addr)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	response, err := client.Get("http://rebind.example/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || string(body) != "pinned" {
		t.Fatalf("pinned request: %d %q", response.StatusCode, body)
	}
	response, err = client.Get("http://rebind.example/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("rebound private address status %d", response.StatusCode)
	}
	mu.Lock()
	count := lookups
	mu.Unlock()
	if count != 2 {
		t.Fatalf("lookup count %d", count)
	}
	for _, shutdown := range []string{"cancel", "close"} {
		t.Run(shutdown, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			accepted := make(chan net.Conn, 1)
			go func() {
				conn, err := listener.Accept()
				if err == nil {
					accepted <- conn
				}
			}()
			ep := endpoint(t, listener.Addr().String())
			tunnel, err := New(Config{Policy: "public_no_lan", Allow: []Endpoint{ep}})
			if err != nil {
				t.Fatal(err)
			}
			addr, cancel, done := startProxy(t, tunnel)
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", listener.Addr(), listener.Addr())
			connected, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			if err != nil || connected.StatusCode != 200 {
				t.Fatalf("CONNECT: %v %v", connected, err)
			}
			upstream := <-accepted
			defer upstream.Close()
			upstream.SetDeadline(time.Now().Add(3 * time.Second))
			if shutdown == "cancel" {
				cancel()
			} else {
				tunnel.Close()
			}
			if _, err = conn.Read(make([]byte, 1)); err != io.EOF {
				t.Errorf("client not closed: %v", err)
			}
			if _, err = upstream.Read(make([]byte, 1)); err != io.EOF {
				t.Errorf("upstream not closed: %v", err)
			}
			select {
			case err = <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Serve did not stop")
			}
		})
	}
	t.Run("failed_connect", func(t *testing.T) {
		p, err := newProxy(Config{Policy: "public_no_lan"}, net.DefaultResolver, dialFunc(func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("test connection refused")
		}))
		if err != nil {
			t.Fatal(err)
		}
		addr, _, _ := startProxy(t, p)
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		fmt.Fprint(conn, "CONNECT 8.8.8.8:443 HTTP/1.1\r\nHost: 8.8.8.8:443\r\n\r\n")
		response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 502 {
			t.Fatalf("failed connect acknowledged: %d", response.StatusCode)
		}
	})
	t.Run("close_http_body", func(t *testing.T) {
		ended := make(chan struct{})
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("stream"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(ended)
		}))
		defer target.Close()
		targetURL, _ := url.Parse(target.URL)
		p, err := New(Config{Policy: "public_no_lan", Allow: []Endpoint{endpoint(t, targetURL.Host)}})
		if err != nil {
			t.Fatal(err)
		}
		addr, _, _ := startProxy(t, p)
		proxyURL, _ := url.Parse("http://" + addr)
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
		response, err := client.Get(target.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body := make([]byte, 6)
		if _, err = io.ReadFull(response.Body, body); err != nil {
			t.Fatal(err)
		}
		p.Close()
		if _, err = response.Body.Read(make([]byte, 1)); err == nil {
			t.Error("response body survived Close")
		}
		select {
		case <-ended:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream body context remained active")
		}
	})
}
