package egress

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Proxy 只服务调用者交付的 listener；Close 同时关闭 HTTP 请求与已劫持的隧道。
type Proxy struct {
	policy      policy
	resolver    resolver
	dialer      dialer
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	closed      bool
	serving     bool
	server      *http.Server
	connections map[*trackedConn]bool
}

func New(config Config) (*Proxy, error) {
	return newProxy(config, net.DefaultResolver, &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second})
}

func newProxy(config Config, r resolver, d dialer) (*Proxy, error) {
	policy, err := makePolicy(config)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Proxy{policy: policy, resolver: r, dialer: d, ctx: ctx, cancel: cancel, connections: map[*trackedConn]bool{}}, nil
}

// Serve 接管 listener；ctx 取消会关闭该代理及其全部现存连接。
func (p *Proxy) Serve(ctx context.Context, listener net.Listener) error {
	p.mu.Lock()
	if p.closed || p.serving {
		p.mu.Unlock()
		return errors.New("proxy closed or already served")
	}
	p.serving = true
	server := &http.Server{Handler: http.HandlerFunc(p.serveHTTP), ReadHeaderTimeout: 15 * time.Second, MaxHeaderBytes: 1 << 20,
		BaseContext: func(net.Listener) context.Context { return p.ctx }, ErrorLog: log.New(io.Discard, "", 0)}
	p.server = server
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			p.Close()
		case <-done:
		}
	}()
	err := server.Serve(listener)
	close(done)
	p.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.cancel()
	server := p.server
	connections := make([]*trackedConn, 0, len(p.connections))
	for c := range p.connections {
		connections = append(connections, c)
	}
	p.mu.Unlock()
	if server != nil {
		server.Close()
	}
	for _, c := range connections {
		c.Close()
	}
	return nil
}

type trackedConn struct {
	net.Conn
	proxy *Proxy
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.proxy.mu.Lock()
	delete(c.proxy.connections, c)
	c.proxy.mu.Unlock()
	return err
}
func (c *trackedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

func (p *Proxy) track(conn net.Conn) (net.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		conn.Close()
		return nil, net.ErrClosed
	}
	c := &trackedConn{Conn: conn, proxy: p}
	p.connections[c] = true
	return c, nil
}

func (p *Proxy) dial(ctx context.Context, ep Endpoint, addresses []netip.Addr) (net.Conn, error) {
	var err error
	for _, ip := range addresses {
		var conn net.Conn
		conn, err = p.dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(ep.Port))))
		if err == nil {
			return p.track(conn)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}

func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var ep Endpoint
	var err error
	if r.Method == http.MethodConnect {
		if r.URL.Scheme != "" || r.URL.User != nil || r.URL.Path != "" || r.URL.Opaque != "" || r.URL.RawQuery != "" || r.ContentLength != 0 || r.URL.Host != r.RequestURI {
			http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
			return
		}
		ep, err = parseAuthority(r.RequestURI, 0)
	} else {
		if r.URL.Scheme != "http" || r.URL.User != nil || r.URL.Opaque != "" || r.URL.Fragment != "" {
			http.Error(w, "absolute http URL required", http.StatusBadRequest)
			return
		}
		ep, err = parseAuthority(r.URL.Host, 80)
	}
	if err != nil {
		http.Error(w, "invalid target authority", http.StatusBadRequest)
		return
	}
	addresses, err := p.policy.resolve(r.Context(), p.resolver, ep)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errDenied) {
			status = http.StatusForbidden
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r, ep, addresses)
		return
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 1 << 20,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return p.dial(ctx, ep, addresses) }}
	defer transport.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Host = r.URL.Host
	out.Header = r.Header.Clone()
	requestConnection := r.Header.Values("Connection")
	removeHopHeaders(out.Header, requestConnection)
	removeHopHeaders(out.Trailer, requestConnection)
	if len(r.Trailer) > 0 || len(r.TransferEncoding) > 0 {
		if out.Trailer == nil {
			out.Trailer = make(http.Header)
		}
		out.Body = &trailerBody{ReadCloser: r.Body, source: r, target: out.Trailer, connection: requestConnection}
	}
	response, err := transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	responseConnection := response.Header.Values("Connection")
	removeHopHeaders(response.Header, responseConnection)
	for name, values := range response.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	trailers := response.Trailer.Clone()
	removeHopHeaders(trailers, responseConnection)
	for name := range trailers {
		w.Header().Add("Trailer", name)
	}
	w.WriteHeader(response.StatusCode)
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	if _, err := io.Copy(flushedWriter{w, controller}, response.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
	trailers = response.Trailer.Clone()
	removeHopHeaders(trailers, responseConnection)
	for name, values := range trailers {
		w.Header()[http.TrailerPrefix+name] = values
	}
}

// 服务端读取原 Body 到 EOF 后才填充原 Trailer；此时同步到传输层持有的副本。
type trailerBody struct {
	io.ReadCloser
	source     *http.Request
	target     http.Header
	connection []string
}

func (body *trailerBody) Read(data []byte) (int, error) {
	n, err := body.ReadCloser.Read(data)
	if err == io.EOF {
		for name, values := range body.source.Trailer {
			body.target[name] = values
		}
		removeHopHeaders(body.target, body.connection)
	}
	return n, err
}

type flushedWriter struct {
	writer     http.ResponseWriter
	controller *http.ResponseController
}

func (w flushedWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

func removeHopHeaders(header http.Header, connection []string) {
	for _, value := range connection {
		for _, name := range strings.Split(value, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		header.Del(name)
	}
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request, ep Endpoint, addresses []netip.Addr) {
	upstream, err := p.dial(r.Context(), ep, addresses)
	if err != nil {
		http.Error(w, "upstream connection failed", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "CONNECT unavailable", http.StatusInternalServerError)
		return
	}
	client, buffer, err := hijacker.Hijack()
	if err != nil {
		return
	}
	client, err = p.track(client)
	if err != nil {
		return
	}
	defer client.Close()
	if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err = buffer.Flush(); err != nil {
		return
	}
	completed := make(chan error, 2)
	go func() {
		_, err := io.Copy(upstream, buffer)
		upstream.(interface{ CloseWrite() error }).CloseWrite()
		completed <- err
	}()
	go func() {
		_, err := io.Copy(client, upstream)
		client.(interface{ CloseWrite() error }).CloseWrite()
		completed <- err
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-completed:
			if err != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}
