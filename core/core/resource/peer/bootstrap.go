package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

const maxPairingBytes = 32 << 10

type pairingRequest struct {
	Invitation string `json:"invitation"`
	Claim      Claim  `json:"claim"`
}

// BootstrapHandler 只消费邀请码；生成邀请码必须由私有且已认证的入口调用 Issue。
// 此 Handler 的请求体含秘密，组装入口不能使用完整 body 日志或通用幂等缓存。
func BootstrapHandler(manager *Invitations) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if r.TLS == nil || r.TLS.Version < tls.VersionTLS13 {
			bootstrapFailure(w, http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			bootstrapFailure(w, http.StatusMethodNotAllowed)
			return
		}
		defer r.Body.Close()
		var request pairingRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairingBytes))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
			bootstrapFailure(w, http.StatusBadRequest)
			return
		}
		invitation, err := ParseInvitation(request.Invitation)
		if err != nil {
			bootstrapFailure(w, http.StatusBadRequest)
			return
		}
		receipt, err := manager.Consume(r.Context(), invitation, request.Claim)
		if err != nil {
			normalized := errs.Normalize(err)
			status := http.StatusForbidden
			if normalized.Reason == "invitation_expired" {
				status = http.StatusGone
			}
			if normalized.Code == errs.Conflict || normalized.Reason == "invitation_used" {
				status = http.StatusConflict
			}
			if normalized.Code == errs.Internal || normalized.Code == errs.Unavailable {
				status = http.StatusServiceUnavailable
			}
			bootstrapFailure(w, status)
			return
		}
		_ = json.NewEncoder(w).Encode(receipt)
	})
}

func bootstrapFailure(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":"pairing_rejected"}`)
}

// BootstrapServer 返回尚未监听的 TLS1.3 服务器；监听地址、生命周期由入口负责。
func BootstrapServer(address string, manager *Invitations) (*http.Server, error) {
	certificate, err := manager.key.TLSCertificate()
	if err != nil {
		return nil, err
	}
	return &http.Server{Addr: address, Handler: BootstrapHandler(manager), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10}, nil
}

// Pair 只通过邀请码公钥指纹认证 HTTPS 对端，验证回执后返回公开事实，不写本机身份。
func Pair(ctx context.Context, invitation Invitation, claim Claim) (Receipt, error) {
	// 重新经过同一外部格式边界，拒绝零值或未经有效解析的邀请。
	parsed, err := ParseInvitation(invitation.Encode())
	if err != nil {
		return Receipt{}, err
	}
	if claim.InvitationID != parsed.id || claim.InviterFingerprint != parsed.fingerprint || claim.Principal != parsed.principal {
		return Receipt{}, errs.New(errs.InvalidInput, "pairing_claim_invalid", "加入声明与邀请码不匹配")
	}
	if err := claim.Node.validate(); err != nil {
		return Receipt{}, err
	}
	if err := verify(claim.Node.PublicKey, claimBytes(claim, parsed.credential), claim.Signature); err != nil {
		return Receipt{}, err
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableKeepAlives:     true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			// 公共 CA 与主机名由邀请码中的节点公钥钉扎替代；TLS 仍验证私钥持有证明。
			InsecureSkipVerify: true,
			VerifyConnection: func(connection tls.ConnectionState) error {
				if len(connection.PeerCertificates) == 0 {
					return errs.New(errs.PermissionDenied, "node_tls_pin_mismatch", "TLS 节点公钥与邀请码不匹配")
				}
				leaf := connection.PeerCertificates[0]
				public, ok := leaf.PublicKey.(ed25519.PublicKey)
				if !ok {
					return errs.New(errs.PermissionDenied, "node_tls_pin_mismatch", "TLS 节点公钥与邀请码不匹配")
				}
				fingerprint, err := Fingerprint("ed25519:" + base64.StdEncoding.EncodeToString(public))
				if err != nil || fingerprint != parsed.fingerprint {
					return errs.New(errs.PermissionDenied, "node_tls_pin_mismatch", "TLS 节点公钥与邀请码不匹配")
				}
				return nil
			},
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	body, _ := json.Marshal(pairingRequest{Invitation: parsed.Encode(), Claim: claim})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.address, bytes.NewReader(body))
	if err != nil {
		return Receipt{}, errs.New(errs.InvalidInput, "pairing_address_invalid", "配对地址无效")
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		failure := errs.New(errs.Unavailable, "pairing_transport_failed", "HTTPS 配对未收到有效回执，请检查地址和节点公钥，并保留原签名声明取回结果")
		failure.SideEffect = errs.SideEffectPossible
		return Receipt{}, failure
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusGone {
		return Receipt{}, expiredInvitation()
	}
	if response.StatusCode != http.StatusOK {
		return Receipt{}, errs.New(errs.Precondition, "pairing_rejected", "节点拒绝配对或返回了重定向，请检查邀请码和原配对请求")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxPairingBytes+1))
	if err != nil || len(data) > maxPairingBytes {
		failure := errs.New(errs.Unavailable, "pairing_receipt_invalid", "配对回执无法读取或超过大小限制，请保留原签名声明取回结果")
		failure.SideEffect = errs.SideEffectPossible
		return Receipt{}, failure
	}
	var receipt Receipt
	if json.Unmarshal(data, &receipt) != nil {
		failure := errs.New(errs.UnknownOutcome, "pairing_receipt_invalid", "节点配对回执格式无效，配对可能已经完成，请保留原签名声明取回结果")
		failure.SideEffect = errs.SideEffectPossible
		return Receipt{}, failure
	}
	if err := verifyReceipt(parsed, claim, receipt); err != nil {
		failure := errs.New(errs.UnknownOutcome, errs.Normalize(err).Reason, "节点配对回执校验失败，配对可能已经完成，请保留原签名声明取回结果")
		failure.SideEffect = errs.SideEffectPossible
		return Receipt{}, failure
	}
	return receipt, nil
}
