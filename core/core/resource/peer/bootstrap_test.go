package peer

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

const sharedPrincipal = "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV"

func bootstrapTestServer(t *testing.T, owner fixture, handler http.Handler) *httptest.Server {
	t.Helper()
	configured, err := BootstrapServer("127.0.0.1:0", owner.manager)
	if err != nil {
		t.Fatal(err)
	}
	if configured.TLSConfig.MinVersion != tls.VersionTLS13 || configured.ReadTimeout == 0 || configured.WriteTimeout == 0 {
		t.Fatal("missing TLS version or server deadlines")
	}
	if handler == nil {
		handler = configured.Handler
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = configured.TLSConfig
	server.Config.ReadTimeout = configured.ReadTimeout
	server.Config.WriteTimeout = configured.WriteTimeout
	server.Config.ReadHeaderTimeout = configured.ReadHeaderTimeout
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func TestBootstrapPairAndReceiptRecovery(t *testing.T) {
	a, b := setup(t, "alpha", sharedPrincipal), setup(t, "beta", sharedPrincipal)
	server := bootstrapTestServer(t, a, nil)
	inv, err := a.manager.Issue(a.ctx, sharedPrincipal, "https-pair", server.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseInvitation(inv.Encode())
	if err != nil || parsed.Principal() != sharedPrincipal {
		t.Fatalf("principal not transported: %v", err)
	}
	claim, err := MakeClaim(parsed, parsed.Principal(), b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := Pair(b.ctx, parsed, claim)
	if err != nil {
		t.Fatal(err)
	}
	var peers int
	if err := b.state.DB().QueryRowContext(b.ctx, `SELECT count(*) FROM res_node`).Scan(&peers); err != nil || peers != 1 {
		t.Fatalf("Pair wrote local trust: %d %v", peers, err)
	}
	if err := b.manager.Confirm(b.ctx, parsed, claim, receipt); err != nil {
		t.Fatal(err)
	}
	recovered, err := Pair(b.ctx, parsed, claim)
	if err != nil || recovered.Signature != receipt.Signature {
		t.Fatalf("repeat claim recovery: %v", err)
	}
	for _, f := range []fixture{a, b} {
		if err := f.state.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM res_node WHERE state='trusted'`).Scan(&peers); err != nil || peers != 2 {
			t.Fatalf("two ended trust: %d %v", peers, err)
		}
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), inv.credential) || strings.Contains(string(data), inv.Encode()) {
		t.Fatal("receipt leaked invitation")
	}
}

func TestBootstrapFingerprintAndRedirectIsolation(t *testing.T) {
	a, b := setup(t, "alpha", sharedPrincipal), setup(t, "beta", sharedPrincipal)
	var calls atomic.Int32
	server := bootstrapTestServer(t, a, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		BootstrapHandler(a.manager).ServeHTTP(w, r)
	}))
	inv, err := a.manager.Issue(a.ctx, sharedPrincipal, "bad-pin", server.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	inv.fingerprint, err = Fingerprint(b.card.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := MakeClaim(inv, sharedPrincipal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Pair(b.ctx, inv, claim)
	if err == nil || calls.Load() != 0 {
		t.Fatalf("wrong pin reached business handler: calls=%d error=%v", calls.Load(), err)
	}
	if strings.Contains(err.Error(), inv.credential) || strings.Contains(err.Error(), inv.Encode()) {
		t.Fatal("transport error leaked secret")
	}
	var redirected atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer destination.Close()
	redirector := bootstrapTestServer(t, a, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	redirectInv, err := a.manager.Issue(a.ctx, sharedPrincipal, "redirect", redirector.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claim, err = MakeClaim(redirectInv, sharedPrincipal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pair(b.ctx, redirectInv, claim); err == nil {
		t.Fatal("redirect accepted")
	}
	if redirected.Load() != 0 {
		t.Fatal("redirect delivered secret to HTTP destination")
	}
	var forged Receipt
	var badJSON atomic.Bool
	forger := bootstrapTestServer(t, a, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if badJSON.Load() {
			_, _ = io.WriteString(w, "{")
			return
		}
		_ = json.NewEncoder(w).Encode(forged)
	}))
	forgedInv, err := a.manager.Issue(a.ctx, sharedPrincipal, "forged-receipt", forger.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	forgedClaim, err := MakeClaim(forgedInv, sharedPrincipal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	forged, err = a.manager.Consume(a.ctx, forgedInv, forgedClaim)
	if err != nil {
		t.Fatal(err)
	}
	forged.Signature = "invalid"
	if _, err := Pair(b.ctx, forgedInv, forgedClaim); err == nil {
		t.Fatal("invalid receipt signature accepted")
	} else if failure := errs.Normalize(err); failure.SideEffect != errs.SideEffectPossible || failure.Code != errs.UnknownOutcome || failure.Reason != "node_signature_invalid" || !strings.Contains(failure.Message, "原签名声明") {
		t.Fatalf("consumed invitation reported as unchanged after invalid signature: %+v", failure)
	}
	badJSON.Store(true)
	if _, err := Pair(b.ctx, forgedInv, forgedClaim); err == nil {
		t.Fatal("invalid receipt JSON accepted")
	} else if failure := errs.Normalize(err); failure.SideEffect != errs.SideEffectPossible || failure.Code != errs.UnknownOutcome || failure.Reason != "pairing_receipt_invalid" {
		t.Fatalf("consumed invitation reported as unchanged after invalid JSON: %+v", failure)
	}
}

func TestBootstrapExpiredInvalidAndBoundPrincipal(t *testing.T) {
	a, b := setup(t, "alpha", sharedPrincipal), setup(t, "beta", sharedPrincipal)
	server := bootstrapTestServer(t, a, nil)
	inv, err := a.manager.Issue(a.ctx, sharedPrincipal, "expires", server.URL, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := MakeClaim(inv, sharedPrincipal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	a.manager.now = func() time.Time { return inv.ExpiresAt() }
	if _, err := Pair(b.ctx, inv, claim); err == nil {
		t.Fatal("expired invitation paired")
	}
	a.manager.now = time.Now
	wrong := inv
	wrong.credential, _ = randomToken()
	wrongClaim, err := MakeClaim(wrong, sharedPrincipal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pair(b.ctx, wrong, wrongClaim); err == nil {
		t.Fatal("invalid credential paired")
	}
	changed := inv
	changed.principal = "prn_01ARZ3NDEKTSV4RRFFQ69G5FAW"
	wrongClaim, err = MakeClaim(changed, changed.principal, b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Pair(b.ctx, changed, wrongClaim); err == nil {
		t.Fatal("modified public principal paired")
	}
	if _, err := MakeClaim(inv, changed.principal, b.card, b.key); err == nil {
		t.Fatal("MakeClaim accepted different principal")
	}
	for _, change := range []func(*invitationWire){
		func(w *invitationWire) { w.Principal = "" },
		func(w *invitationWire) { w.Principal = "prn_not_a_ulid" },
		func(w *invitationWire) { w.Fingerprint = "sha256:invalid" },
	} {
		wire := invitationWire{inv.id, inv.principal, inv.address, inv.fingerprint, inv.credential, inv.expiresAt}
		change(&wire)
		data, _ := json.Marshal(wire)
		if _, err := ParseInvitation("unimi-join:" + base64.RawURLEncoding.EncodeToString(data)); err == nil {
			t.Fatal("malformed invitation parsed")
		}
	}
	largeClaim := claim
	largeClaim.Node.Label = strings.Repeat("x", maxPairingBytes+1)
	largeBody, err := json.Marshal(pairingRequest{Invitation: inv.Encode(), Claim: largeClaim})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "https://peer.test", strings.NewReader(string(largeBody)))
	request.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
	response := httptest.NewRecorder()
	BootstrapHandler(a.manager).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), inv.credential) {
		t.Fatal("invalid body handling")
	}
}
