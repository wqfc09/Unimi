package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	contractcrypto "github.com/wqfc09/unimi/core/contract/crypto"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	secretenvelope "github.com/wqfc09/unimi/core/contract/roles/secret"
	transportrole "github.com/wqfc09/unimi/core/contract/roles/transport"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
)

const (
	secretRequestDomain   = "unimi.secret.get.v1"
	secretGetPath         = "/secrets/get"
	maxSecretRequestBytes = 8 << 10
	maxSecretValueBytes   = 1 << 20
)

var secretReference = regexp.MustCompile(`^secret://[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

type secretGrantKey struct {
	node      string
	principal string
}

// SecretGrant 是一个节点、用户和精确引用的只读授权集合。
// 引用在构造时复制，之后不能由调用方切片修改。
type SecretGrant struct {
	node      string
	principal string
	refs      map[string]struct{}
}

// NewSecretGrant 校验一个静态的节点、用户和精确秘密引用授权。
func NewSecretGrant(node, principal string, refs []string) (SecretGrant, error) {
	if !validSecretID(node, ids.KindNode) || !validSecretID(principal, ids.KindPrincipal) || len(refs) == 0 {
		return SecretGrant{}, errs.New(errs.InvalidInput, "secret_grant_invalid", "秘密授权需要有效节点、用户和至少一个精确引用")
	}
	grant := SecretGrant{node: node, principal: principal, refs: make(map[string]struct{}, len(refs))}
	for _, ref := range refs {
		if !secretReference.MatchString(ref) {
			return SecretGrant{}, errs.New(errs.InvalidInput, "secret_ref_invalid", "秘密授权只接受精确 secret:// 引用")
		}
		if _, exists := grant.refs[ref]; exists {
			return SecretGrant{}, errs.New(errs.Conflict, "secret_ref_duplicate", "秘密授权引用重复")
		}
		grant.refs[ref] = struct{}{}
	}
	return grant, nil
}

// Allows 只匹配为同一个节点与用户明确登记的完整引用。
func (g SecretGrant) Allows(node, principal, ref string) bool {
	_, allowed := g.refs[ref]
	return g.node == node && g.principal == principal && allowed
}

// HasReferencePrefix 用于决定是否开启入口；请求仍须通过 Allows。
func (g SecretGrant) HasReferencePrefix(node, prefix string) bool {
	if g.node != node {
		return false
	}
	for ref := range g.refs {
		if strings.HasPrefix(ref, prefix) {
			return true
		}
	}
	return false
}

// NewSecretHandler 构造独立的秘密读取入口。空授权列表保持默认拒绝。
func NewSecretHandler(trust *Trust, reader host.SecretReader, grants ...SecretGrant) (http.Handler, error) {
	if trust == nil || trust.state == nil || reader == nil {
		return nil, errs.New(errs.InvalidInput, "secret_handler_invalid", "秘密读取入口需要节点信任库和只读后端")
	}
	authorized := make(map[secretGrantKey]map[string]struct{}, len(grants))
	for _, grant := range grants {
		if grant.refs == nil || grant.node == "" || grant.principal == "" {
			return nil, errs.New(errs.InvalidInput, "secret_grant_invalid", "秘密读取入口收到未构造的授权")
		}
		key := secretGrantKey{node: grant.node, principal: grant.principal}
		refs := authorized[key]
		if refs == nil {
			refs = make(map[string]struct{}, len(grant.refs))
			authorized[key] = refs
		}
		for ref := range grant.refs {
			refs[ref] = struct{}{}
		}
	}
	return &secretHandler{trust: trust, reader: reader, grants: authorized}, nil
}

type secretHandler struct {
	trust      *Trust
	reader     host.SecretReader
	grants     map[secretGrantKey]map[string]struct{}
	signer     *nodekey.Key
	encryption *nodekey.EncryptionKey
}

type secretGetRequest struct {
	Node       string                     `json:"node"`
	Principal  string                     `json:"principal"`
	Ref        string                     `json:"ref"`
	Auth       secretenvelope.RequestAuth `json:"auth,omitempty"`
	Encryption string                     `json:"encryption,omitempty"`
}

type secretTransportError struct {
	Error string `json:"error"`
}

// NewSecretHandlerSecure enables signed requests and application-encrypted responses.
// The legacy constructor remains available for local fixtures; production peer
// wiring should use this constructor so a relay never sees plaintext.
func NewSecretHandlerSecure(trust *Trust, reader host.SecretReader, signer *nodekey.Key, encryption *nodekey.EncryptionKey, grants ...SecretGrant) (http.Handler, error) {
	h, err := NewSecretHandler(trust, reader, grants...)
	if err != nil {
		return nil, err
	}
	if signer == nil || encryption == nil {
		return nil, errs.New(errs.InvalidInput, "secret_handler_crypto_required", "安全秘密入口需要签名和加密密钥")
	}
	result := h.(*secretHandler)
	result.signer, result.encryption = signer, encryption
	return result, nil
}

func (h *secretHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	if r.TLS == nil || r.TLS.Version < tls.VersionTLS13 || len(r.TLS.PeerCertificates) == 0 {
		writeSecretTransportError(w, http.StatusForbidden, "secret_access_denied")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeSecretTransportError(w, http.StatusMethodNotAllowed, "secret_request_invalid")
		return
	}
	if r.URL.Path != secretGetPath || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Fragment != "" {
		writeSecretTransportError(w, http.StatusNotFound, "secret_request_invalid")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeSecretTransportError(w, http.StatusUnsupportedMediaType, "secret_request_invalid")
		return
	}
	var request secretGetRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSecretRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeSecretTransportError(w, http.StatusRequestEntityTooLarge, "secret_request_invalid")
		} else {
			writeSecretTransportError(w, http.StatusBadRequest, "secret_request_invalid")
		}
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF || !validSecretID(request.Node, ids.KindNode) || !validSecretID(request.Principal, ids.KindPrincipal) || !secretReference.MatchString(request.Ref) {
		writeSecretTransportError(w, http.StatusBadRequest, "secret_request_invalid")
		return
	}
	clientPublic, ok := publicKeyFromCertificate(r.TLS.PeerCertificates[0])
	if !ok {
		writeSecretTransportError(w, http.StatusForbidden, "secret_access_denied")
		return
	}
	if _, err := h.trust.Principal(r.Context(), request.Node, clientPublic, request.Principal); err != nil {
		writeSecretTransportError(w, http.StatusForbidden, "secret_access_denied")
		return
	}
	secureRequest := h.signer != nil && request.Auth.Signature != ""
	if h.signer != nil && request.Auth.Signature != "" {
		if request.Auth.Version != secretenvelope.EnvelopeVersion || request.Auth.Node != request.Node || request.Auth.Principal != request.Principal || request.Auth.Ref != request.Ref || request.Auth.Signer != clientPublic || request.Auth.Nonce == "" {
			writeSecretTransportError(w, http.StatusForbidden, "secret_request_signature_invalid")
			return
		}
		sig, decodeErr := base64.RawStdEncoding.Strict().DecodeString(request.Auth.Signature)
		clientKey, keyOK := parseEdPublic(clientPublic)
		if decodeErr != nil || !keyOK || contractcrypto.Verify(clientKey, unsignedRequest(request.Auth), sig) != nil {
			writeSecretTransportError(w, http.StatusForbidden, "secret_request_signature_invalid")
			return
		}
		if request.Encryption == "" {
			writeSecretTransportError(w, http.StatusForbidden, "secret_response_key_required")
			return
		}
	}
	if _, allowed := h.grants[secretGrantKey{node: request.Node, principal: request.Principal}][request.Ref]; !allowed {
		writeSecretTransportError(w, http.StatusForbidden, "secret_access_denied")
		return
	}
	value, err := h.reader.Get(r.Context(), request.Ref)
	if err != nil || len(value) > maxSecretValueBytes {
		writeSecretTransportError(w, http.StatusServiceUnavailable, "secret_unavailable")
		return
	}
	if h.encryption != nil && secureRequest {
		recipient, decodeErr := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(request.Encryption, "x25519:"))
		if decodeErr != nil || len(recipient) != 32 {
			writeSecretTransportError(w, http.StatusBadRequest, "secret_response_key_invalid")
			return
		}
		env, sealErr := secretenvelope.Seal(recipient, value, []byte(request.Auth.Nonce), h.signer, h.signer.Public())
		if sealErr != nil {
			writeSecretTransportError(w, http.StatusServiceUnavailable, "secret_unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(env)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(value)
}

func writeSecretTransportError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(secretTransportError{Error: code})
}

func validSecretID(value string, expected ids.Kind) bool {
	kind, _, err := ids.Parse(value)
	return err == nil && kind == expected
}

func unsignedRequest(auth secretenvelope.RequestAuth) []byte {
	auth.Signature = ""
	b, _ := json.Marshal(auth)
	return b
}

func parseEdPublic(value string) (ed25519.PublicKey, bool) {
	encoded, ok := strings.CutPrefix(value, "ed25519:")
	if !ok {
		return nil, false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, false
	}
	return ed25519.PublicKey(decoded), true
}

func publicKeyFromCertificate(certificate *x509.Certificate) (string, bool) {
	if certificate == nil {
		return "", false
	}
	key, ok := certificate.PublicKey.(ed25519.PublicKey)
	if !ok || len(key) != ed25519.PublicKeySize {
		return "", false
	}
	return "ed25519:" + base64.StdEncoding.EncodeToString(key), true
}

// SecretClient 每次读取都重新检查目标节点信任并新建无代理、无重定向的连接。
type SecretClient struct {
	localNode  string
	key        *nodekey.Key
	trust      *Trust
	encryption *nodekey.EncryptionKey
}

func NewSecretClientSecure(localNode string, key *nodekey.Key, encryption *nodekey.EncryptionKey, trust *Trust) (*SecretClient, error) {
	client, err := NewSecretClient(localNode, key, trust)
	if err != nil {
		return nil, err
	}
	if encryption == nil {
		return nil, errs.New(errs.InvalidInput, "secret_client_crypto_required", "安全秘密客户端需要加密密钥")
	}
	client.encryption = encryption
	return client, nil
}

// NewSecretClient 绑定本机节点身份与本机信任库。
func NewSecretClient(localNode string, key *nodekey.Key, trust *Trust) (*SecretClient, error) {
	if !validSecretID(localNode, ids.KindNode) || key == nil || trust == nil || trust.state == nil {
		return nil, errs.New(errs.InvalidInput, "secret_client_invalid", "秘密读取客户端需要本机节点密钥和信任库")
	}
	return &SecretClient{localNode: localNode, key: key, trust: trust}, nil
}

// Get 只读取明确节点上、明确用户获准的精确引用。
func (c *SecretClient) Get(ctx context.Context, targetNode, address, principal, ref string) ([]byte, error) {
	return c.GetWithRoute(ctx, targetNode, address, principal, ref, transportrole.Properties{})
}

// GetWithRoute rejects relayed routes until request signing and response
// encryption are available. A relay must never receive a plaintext secret;
// callers should select a direct route or report this machine-readable error.
func (c *SecretClient) GetWithRoute(ctx context.Context, targetNode, address, principal, ref string, properties transportrole.Properties) ([]byte, error) {
	if properties.Relayed {
		return nil, errs.New(errs.Unavailable, "secret_transport_requires_direct", "秘密传输的中转加密尚未启用，请选择直连路线")
	}
	if !validSecretID(targetNode, ids.KindNode) || !validSecretID(principal, ids.KindPrincipal) || !secretReference.MatchString(ref) {
		return nil, errs.New(errs.InvalidInput, "secret_request_invalid", "秘密读取需要有效节点、用户和精确引用")
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errs.New(errs.InvalidInput, "secret_address_invalid", "秘密读取需要无附加路径、查询串或片段的 HTTPS 地址")
	}
	public, err := c.trust.PublicKey(ctx, targetNode)
	if err != nil {
		return nil, err
	}
	certificate, err := c.key.TLSCertificate()
	if err != nil {
		return nil, errs.Wrap(err, errs.Unavailable, "secret_client_certificate_failed", "无法准备节点身份凭据")
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 8 << 10,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS13,
			Certificates:       []tls.Certificate{certificate},
			InsecureSkipVerify: true,
			VerifyConnection: func(connection tls.ConnectionState) error {
				if connection.Version >= tls.VersionTLS13 && len(connection.PeerCertificates) > 0 {
					if peerPublic, ok := publicKeyFromCertificate(connection.PeerCertificates[0]); ok && peerPublic == public {
						return nil
					}
				}
				return errs.New(errs.PermissionDenied, "secret_peer_pin_mismatch", "对端公钥与目标节点的当前信任记录不匹配")
			},
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	requestData := secretGetRequest{Node: c.localNode, Principal: principal, Ref: ref}
	if c.encryption != nil {
		nonceBytes := make([]byte, 24)
		if _, err := io.ReadFull(rand.Reader, nonceBytes); err != nil {
			return nil, errs.Wrap(err, errs.Unavailable, "secret_nonce_failed", "无法生成秘密请求随机数")
		}
		nonce := base64.RawStdEncoding.EncodeToString(nonceBytes)
		requestData.Encryption = c.encryption.Public()
		requestData.Auth = secretenvelope.RequestAuth{Version: secretenvelope.EnvelopeVersion, Node: c.localNode, Principal: principal, Ref: ref, Nonce: nonce, Signer: c.key.Public()}
		sig, err := contractcrypto.SignWithSigner(c.key, unsignedRequest(requestData.Auth))
		if err != nil {
			return nil, errs.Wrap(err, errs.Internal, "secret_request_sign_failed", "无法签署秘密请求")
		}
		requestData.Auth.Signature = base64.RawStdEncoding.EncodeToString(sig)
	}
	body, _ := json.Marshal(requestData)
	u.Path = secretGetPath
	u.RawPath = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errs.New(errs.InvalidInput, "secret_address_invalid", "秘密读取地址无效")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errs.New(errs.Cancelled, "secret_request_cancelled", "秘密读取请求已取消")
		}
		return nil, errs.Wrap(err, errs.Unavailable, "secret_transport_failed", "秘密读取连接失败或对端身份校验未通过")
	}
	defer response.Body.Close()
	mediaType, _, typeErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || typeErr != nil || (c.encryption == nil && mediaType != "application/octet-stream") || (c.encryption != nil && mediaType != "application/json") {
		// Preserve the transport boundary while retaining a machine-readable peer code.
		var failure secretTransportError
		_ = json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&failure)
		if failure.Error != "" {
			return nil, errs.New(errs.Unavailable, "secret_"+failure.Error, "对端拒绝秘密读取")
		}
		return nil, errs.New(errs.Unavailable, "secret_request_rejected", "对端拒绝秘密读取或返回了无效响应")
	}
	if c.encryption != nil {
		var env secretenvelope.Envelope
		if err := json.NewDecoder(io.LimitReader(response.Body, maxSecretValueBytes+1)).Decode(&env); err != nil {
			return nil, errs.New(errs.Unavailable, "secret_response_invalid", "秘密响应无法读取")
		}
		private, err := c.encryption.PrivateKey()
		if err != nil {
			return nil, errs.Wrap(err, errs.Unavailable, "secret_response_key_unavailable", "本机秘密解密密钥不可用")
		}
		serverKey, ok := parseEdPublic(public)
		if !ok {
			return nil, errs.New(errs.Unavailable, "secret_peer_key_invalid", "对端签名公钥无效")
		}
		value, err := secretenvelope.Open(env, private, []byte(requestData.Auth.Nonce), serverKey)
		if err != nil {
			return nil, errs.New(errs.Unavailable, "secret_response_invalid", "秘密响应验签或解密失败")
		}
		return value, nil
	}
	value, err := io.ReadAll(io.LimitReader(response.Body, maxSecretValueBytes+1))
	if err != nil || len(value) > maxSecretValueBytes {
		return nil, errs.New(errs.Unavailable, "secret_response_invalid", "秘密响应无法读取或超过大小限制")
	}
	return value, nil
}
