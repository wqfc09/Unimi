package peer

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wqfc09/unimi/core/contract/ids"
)

const secretTransportRef = "secret://test/provider-token"

type secretTransportReader struct {
	value []byte
	err   error
	calls atomic.Int32
}

func (r *secretTransportReader) Get(_ context.Context, _ string) ([]byte, error) {
	r.calls.Add(1)
	return append([]byte(nil), r.value...), r.err
}

type secretTransportFixture struct {
	owner  fixture
	caller fixture
	server *httptest.Server
	reader *secretTransportReader
	client *SecretClient
	other  string
}

func setupSecretTransport(t *testing.T) *secretTransportFixture {
	t.Helper()
	owner := setup(t, "secretowner", channelPrincipal)
	caller := setup(t, "secretcaller", channelPrincipal)
	if err := owner.state.WithTx(owner.ctx, func(ctx context.Context, tx *sql.Tx) error {
		return saveTrust(ctx, tx, caller.card)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.state.DB().ExecContext(owner.ctx, `UPDATE res_node SET can_act_for=? WHERE id=?`, `["`+channelPrincipal+`"]`, caller.card.Node); err != nil {
		t.Fatal(err)
	}
	if err := caller.state.WithTx(caller.ctx, func(ctx context.Context, tx *sql.Tx) error {
		return saveTrust(ctx, tx, owner.card)
	}); err != nil {
		t.Fatal(err)
	}
	other := string(ids.NewPrincipal())
	if _, err := owner.state.DB().ExecContext(owner.ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'other',0,0)`, other); err != nil {
		t.Fatal(err)
	}
	refs := []string{secretTransportRef}
	grant, err := NewSecretGrant(caller.card.Node, channelPrincipal, refs)
	if err != nil {
		t.Fatal(err)
	}
	refs[0] = "secret://test/changed"
	reader := &secretTransportReader{value: []byte("temporary-fake-secret")}
	handler, err := NewSecretHandler(NewTrust(owner.state), reader, grant)
	if err != nil {
		t.Fatal(err)
	}
	serverCertificate, err := owner.key.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{serverCertificate}, ClientAuth: tls.RequestClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)
	client, err := NewSecretClient(caller.card.Node, caller.key, NewTrust(caller.state))
	if err != nil {
		t.Fatal(err)
	}
	return &secretTransportFixture{owner: owner, caller: caller, server: server, reader: reader, client: client, other: other}
}

func TestSecretTransportAuthorizationAndPrivateResponses(t *testing.T) {
	f := setupSecretTransport(t)
	value, err := f.client.Get(f.caller.ctx, f.owner.card.Node, f.server.URL, channelPrincipal, secretTransportRef)
	if err != nil || string(value) != string(f.reader.value) {
		t.Fatalf("authorized read returned %q, %v", value, err)
	}
	if f.reader.calls.Load() != 1 {
		t.Fatalf("reader calls = %d, want 1", f.reader.calls.Load())
	}

	if _, err := f.client.Get(f.caller.ctx, f.owner.card.Node, f.server.URL, channelPrincipal, "secret://test/changed"); err == nil {
		t.Fatal("mutating the grant input slice changed its authorization")
	}
	if _, err := f.client.Get(f.caller.ctx, f.owner.card.Node, f.server.URL, f.other, secretTransportRef); err == nil {
		t.Fatal("unrepresented principal was authorized")
	}
	if _, err := f.client.Get(f.caller.ctx, f.owner.card.Node, f.server.URL, channelPrincipal, "secret://test/other"); err == nil {
		t.Fatal("unlisted reference was authorized")
	}
	if f.reader.calls.Load() != 1 {
		t.Fatalf("denied reads reached SecretReader: calls = %d", f.reader.calls.Load())
	}

	clientCertificate, err := f.caller.key.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	response := rawSecretPost(t, rawSecretHTTPClient(t, f.owner.card.PublicKey, &clientCertificate, false), f.server.URL, f.caller.card.Node, channelPrincipal, secretTransportRef)
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || string(body) != string(f.reader.value) || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("private response status=%d cache=%q body=%q read=%v", response.StatusCode, response.Header.Get("Cache-Control"), body, readErr)
	}

	response = rawSecretPost(t, rawSecretHTTPClient(t, f.owner.card.PublicKey, nil, false), f.server.URL, f.caller.card.Node, channelPrincipal, secretTransportRef)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing client certificate status = %d", response.StatusCode)
	}
	response = rawSecretPost(t, rawSecretHTTPClient(t, f.owner.card.PublicKey, &clientCertificate, false), f.server.URL, f.owner.card.Node, channelPrincipal, secretTransportRef)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong request node status = %d", response.StatusCode)
	}
	if f.reader.calls.Load() != 2 {
		t.Fatalf("only the two authorized requests may reach the reader, got %d", f.reader.calls.Load())
	}

	f.reader.err = errors.New("DO_NOT_LEAK_BACKEND_ERROR")
	response = rawSecretPost(t, rawSecretHTTPClient(t, f.owner.card.PublicKey, &clientCertificate, false), f.server.URL, f.caller.card.Node, channelPrincipal, secretTransportRef)
	errorBody, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusServiceUnavailable || strings.Contains(string(errorBody), "DO_NOT_LEAK_BACKEND_ERROR") || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("backend error leaked or was cacheable: status=%d headers=%v body=%q read=%v", response.StatusCode, response.Header, errorBody, readErr)
	}
}

func TestSecretTransportRechecksTrustOnReusedConnection(t *testing.T) {
	f := setupSecretTransport(t)
	clientCertificate, err := f.caller.key.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	client := rawSecretHTTPClient(t, f.owner.card.PublicKey, &clientCertificate, true)
	response := rawSecretPost(t, client, f.server.URL, f.caller.card.Node, channelPrincipal, secretTransportRef)
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first request status = %d", response.StatusCode)
	}
	if _, err := f.owner.state.DB().ExecContext(f.owner.ctx, `UPDATE res_node SET state='revoked' WHERE id=?`, f.caller.card.Node); err != nil {
		t.Fatal(err)
	}
	reused := false
	ctx := httptrace.WithClientTrace(f.caller.ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
	response = rawSecretPostContext(t, ctx, client, f.server.URL, f.caller.card.Node, channelPrincipal, secretTransportRef)
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if !reused {
		t.Fatal("test did not reuse the established TLS connection")
	}
	if response.StatusCode != http.StatusForbidden || f.reader.calls.Load() != 1 {
		t.Fatalf("revoked connection read status=%d reader_calls=%d", response.StatusCode, f.reader.calls.Load())
	}
}

func TestSecretClientRejectsWrongServerPin(t *testing.T) {
	f := setupSecretTransport(t)
	rogue := setup(t, "secretrogue", channelPrincipal)
	certificate, err := rogue.key.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, ClientAuth: tls.RequestClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)
	if _, err := f.client.Get(f.caller.ctx, f.owner.card.Node, server.URL, channelPrincipal, secretTransportRef); err == nil {
		t.Fatal("client accepted a TLS certificate that does not match the target node pin")
	}
	if reached.Load() != 0 {
		t.Fatalf("HTTP handler reached before target pin verification: %d", reached.Load())
	}
}

func rawSecretHTTPClient(t *testing.T, serverPublic string, clientCertificate *tls.Certificate, keepAlive bool) *http.Client {
	t.Helper()
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true}
	if clientCertificate != nil {
		tlsConfig.Certificates = []tls.Certificate{*clientCertificate}
	}
	if serverPublic != "" {
		tlsConfig.VerifyConnection = func(connection tls.ConnectionState) error {
			if len(connection.PeerCertificates) == 0 {
				return errors.New("missing test server certificate")
			}
			public, ok := publicKeyFromCertificate(connection.PeerCertificates[0])
			if !ok || public != serverPublic {
				return errors.New("wrong test server public key")
			}
			return nil
		}
	}
	transport := &http.Transport{Proxy: nil, TLSClientConfig: tlsConfig, DisableKeepAlives: !keepAlive}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func rawSecretPost(t *testing.T, client *http.Client, address, node, principal, ref string) *http.Response {
	t.Helper()
	return rawSecretPostContext(t, context.Background(), client, address, node, principal, ref)
}

func rawSecretPostContext(t *testing.T, ctx context.Context, client *http.Client, address, node, principal, ref string) *http.Response {
	t.Helper()
	body, err := json.Marshal(secretGetRequest{Node: node, Principal: principal, Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address+secretGetPath, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}
