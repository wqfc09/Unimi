package peer

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/envelope"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	"github.com/wqfc09/unimi/core/core/store"
)

type fixture struct {
	ctx     context.Context
	state   *store.Store
	card    Card
	key     *nodekey.Key
	manager *Invitations
}

func setup(t *testing.T, name, principal string) fixture {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	// Store.Open loads the node key from the database parent directory. Keep
	// the fixture's TLS/event signer identical to that durable signer.
	key, err := nodekey.LoadOrCreate(filepath.Join(home, "node-key.pem"), true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(ctx, filepath.Join(home, "state.db"), "node_"+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := state.Close(); err != nil {
			t.Error(err)
		}
	})
	card := Card{Node: "node_" + name, PublicKey: key.Public(), Label: name, PathName: name, Profile: "minimal", Platform: "linux"}
	_, err = state.DB().ExecContext(ctx, `INSERT INTO res_node(id,label,path_name,pubkey,profile,platform,is_self,state,trusted_at) VALUES(?,?,?,?,'minimal','linux',1,'trusted',0)`, card.Node, name, name, key.Public())
	if err != nil {
		t.Fatal(err)
	}
	_, err = state.DB().ExecContext(ctx, `INSERT INTO authz_principal(id,label,is_owner,created_at) VALUES(?,'owner',1,0)`, principal)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewInvitations(ctx, state, card, key)
	if err != nil {
		t.Fatal(err)
	}
	return fixture{ctx, state, card, key, m}
}

func TestInvitationLifetimeAndSecrets(t *testing.T) {
	a := setup(t, "alpha", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	b := setup(t, "beta", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	inv, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "request-1", "https://alpha.test/nodes", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "request-1", "https://alpha.test/nodes", time.Minute)
	if err != nil || replay.Encode() != inv.Encode() {
		t.Fatalf("memory replay: %v", err)
	}
	if _, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "request-1", "https://other.test", time.Minute); err == nil {
		t.Fatal("changed input accepted")
	}
	if _, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "too-long", "https://alpha.test", 11*time.Minute); err == nil {
		t.Fatal("long ttl accepted")
	}
	if strings.Contains(fmt.Sprintf("%+v", inv), inv.credential) {
		t.Fatal("formatter leaked credential")
	}
	if _, err := json.Marshal(inv); err == nil {
		t.Fatal("secret serialized through generic JSON")
	}
	parsed, err := ParseInvitation(inv.Encode())
	if err != nil || parsed.Encode() != inv.Encode() {
		t.Fatalf("invitation decode: %v", err)
	}
	claim, err := MakeClaim(parsed, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	wrong := parsed
	wrong.credential, _ = randomToken()
	if _, err := a.manager.Consume(a.ctx, wrong, claim); err == nil {
		t.Fatal("wrong credential accepted")
	}
	wrongClaim := claim
	wrongClaim.Node.Node = "node_other"
	if _, err := a.manager.Consume(a.ctx, parsed, wrongClaim); err == nil {
		t.Fatal("changed source accepted")
	}
	wrongClaim = claim
	wrongClaim.Principal = "prn_01ARZ3NDEKTSV4RRFFQ69G5FAW"
	wrongClaim.Signature = sign(b.key, claimBytes(wrongClaim, parsed.credential))
	if _, err := a.manager.Consume(a.ctx, parsed, wrongClaim); err == nil {
		t.Fatal("different principal merged")
	}
	a.manager.now = func() time.Time { return inv.ExpiresAt() }
	if _, err := a.manager.Consume(a.ctx, parsed, claim); err == nil {
		t.Fatal("expired invite accepted")
	}
	if _, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "request-1", "https://alpha.test/nodes", time.Minute); err == nil {
		t.Fatal("expired request reissued")
	}
	var row string
	if err := a.state.DB().QueryRowContext(a.ctx, `SELECT principal||request_key||id||address||expires_at||state||COALESCE(claim,'')||COALESCE(receipt,'') FROM pairing_invitation`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, inv.credential) || strings.Contains(row, inv.Encode()) {
		t.Fatal("SQL contains secret")
	}
}

func TestPairingConcurrentConsumptionAndRestart(t *testing.T) {
	a := setup(t, "alpha", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	b := setup(t, "beta", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	c := setup(t, "gamma", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	inv, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "pair", "https://alpha.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claims := make([]Claim, 2)
	claims[0], err = MakeClaim(inv, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	claims[1], err = MakeClaim(inv, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", c.card, c.key)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		i       int
		receipt Receipt
		err     error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for i := range claims {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, e := a.manager.Consume(a.ctx, inv, claims[i])
			results <- outcome{i, r, e}
		}(i)
	}
	wg.Wait()
	close(results)
	var winner outcome
	success := 0
	for result := range results {
		if result.err == nil {
			success++
			winner = result
		}
	}
	if success != 1 {
		t.Fatalf("successful distinct consumers: %d", success)
	}
	joiner := b
	if winner.i == 1 {
		joiner = c
	}
	if err := joiner.manager.Confirm(joiner.ctx, inv, claims[winner.i], winner.receipt); err != nil {
		t.Fatal(err)
	}
	if err := joiner.manager.Confirm(joiner.ctx, inv, claims[winner.i], winner.receipt); err != nil {
		t.Fatalf("confirm replay: %v", err)
	}
	uncompleted, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "uncompleted", "https://alpha.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := NewInvitations(a.ctx, a.state, a.card, a.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "uncompleted", "https://alpha.test", time.Minute); err == nil {
		t.Fatal("old request silently reissued")
	}
	claim, err := MakeClaim(uncompleted, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", c.card, c.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Consume(a.ctx, uncompleted, claim); err == nil {
		t.Fatal("unfinished invitation survived restart")
	}
	recovered, err := restarted.Consume(a.ctx, inv, claims[winner.i])
	if err != nil || recovered.Signature != winner.receipt.Signature {
		t.Fatalf("public receipt recovery: %v", err)
	}
	for _, f := range []fixture{a, joiner} {
		var count int
		if err := f.state.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM res_node WHERE state='trusted'`).Scan(&count); err != nil || count != 2 {
			t.Fatalf("paired identity lost: %d %v", count, err)
		}
	}
	if _, err := restarted.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "fresh", "https://alpha.test", time.Minute); err != nil {
		t.Fatal(err)
	}
	var row string
	if err := a.state.DB().QueryRowContext(a.ctx, `SELECT COALESCE(claim,'')||COALESCE(receipt,'') FROM pairing_invitation WHERE request_key='pair'`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, inv.credential) {
		t.Fatal("consumed record leaked credential")
	}
}

func TestHandshakeMutualProofAndTampering(t *testing.T) {
	a := setup(t, "alpha", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	b := setup(t, "beta", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV")
	inv, err := a.manager.Issue(a.ctx, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "pair", "https://alpha.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := MakeClaim(inv, "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", b.card, b.key)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := a.manager.Consume(a.ctx, inv, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.manager.Confirm(b.ctx, inv, claim, receipt); err != nil {
		t.Fatal(err)
	}
	server, err := NewHandshakes(a.card, a.key, NewTrust(a.state), "1", []string{"stream", "read", "read"})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewHandshakes(b.card, b.key, NewTrust(b.state), "1", []string{"read", "events"})
	if err != nil {
		t.Fatal(err)
	}

	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	if err := left.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := right.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	serverResult := make(chan error, 1)
	go func() {
		decoder, encoder := json.NewDecoder(left), json.NewEncoder(left)
		var hello envelope.Message
		if err := decoder.Decode(&hello); err != nil {
			serverResult <- err
			return
		}
		h, welcome, err := server.AcceptHello(a.ctx, hello)
		if err != nil {
			serverResult <- err
			return
		}
		if err := encoder.Encode(welcome); err != nil {
			serverResult <- err
			return
		}
		// 真实连接循环常复用消息变量，历史 hello 的 RawMessage 必须独立保留。
		if err := decoder.Decode(&hello); err != nil {
			serverResult <- err
			return
		}
		session, err := h.AcceptProof(a.ctx, hello)
		if err == nil && (session.Node != b.card.Node || strings.Join(session.Features, ",") != "read") {
			err = fmt.Errorf("invalid server session: %+v", session)
		}
		serverResult <- err
	}()
	h, hello, err := client.Start(b.ctx, a.card.Node)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(right).Encode(hello); err != nil {
		t.Fatal(err)
	}
	var welcome envelope.Message
	if err := json.NewDecoder(right).Decode(&welcome); err != nil {
		t.Fatal(err)
	}
	proof, session, err := h.AcceptWelcome(b.ctx, welcome)
	if err != nil || session.Node != a.card.Node || strings.Join(session.Features, ",") != "read" {
		t.Fatalf("client session: %+v %v", session, err)
	}
	if err := json.NewEncoder(right).Encode(proof); err != nil {
		t.Fatal(err)
	}
	if err := <-serverResult; err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.AcceptHello(a.ctx, hello); err == nil {
		t.Fatal("hello replay accepted")
	}
	if _, _, err := h.AcceptWelcome(b.ctx, welcome); err == nil {
		t.Fatal("welcome replay accepted")
	}
	t.Run("specified signature bytes", func(t *testing.T) {
		message := envelope.Message{Version: 1, Type: envelope.Hello, ID: "m_example", From: "node_b", To: "node_a", Body: json.RawMessage(`{"node":"node_b","pubkey":"ed25519:example","contract":"1","features":["a&b"],"now":1,"nonce_b":"nonce","sig":"existing"}`)}
		actual, err := signatureBytes(message, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		expected := `{"domain":"unimi.node-handshake.v1","stage":"hello","message":{"v":1,"type":"hello","id":"m_example","from":"node_b","to":"node_a","reply_to":"","body":{"node":"node_b","pubkey":"ed25519:example","contract":"1","features":["a\u0026b"],"now":1,"nonce_b":"nonce","sig":""}},"hello":null,"welcome":null}`
		if string(actual) != expected {
			t.Fatalf("signature bytes changed:\n%s", actual)
		}
	})

	t.Run("defined source and business fields", func(t *testing.T) {
		for _, change := range []func(*envelope.Message){
			func(m *envelope.Message) { m.From = "node_other" },
			func(m *envelope.Message) { m.To = "node_other" },
			func(m *envelope.Message) { m.Principal = "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV" },
			func(m *envelope.Message) {
				var body envelope.HelloBody
				_ = json.Unmarshal(m.Body, &body)
				body.Features = []string{"exec"}
				m.Body, _ = json.Marshal(body)
			},
			func(m *envelope.Message) {
				var body envelope.HelloBody
				_ = json.Unmarshal(m.Body, &body)
				body.Pubkey = a.key.Public()
				m.Body, _ = json.Marshal(body)
			},
		} {
			_, message, err := client.Start(b.ctx, a.card.Node)
			if err != nil {
				t.Fatal(err)
			}
			change(&message)
			if _, _, err := server.AcceptHello(a.ctx, message); err == nil {
				t.Fatal("changed handshake accepted")
			}
		}
	})
	t.Run("version challenge and deadline", func(t *testing.T) {
		incompatible, err := NewHandshakes(b.card, b.key, NewTrust(b.state), "2", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, message, err := incompatible.Start(b.ctx, a.card.Node)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := server.AcceptHello(a.ctx, message); err == nil {
			t.Fatal("contract mismatch accepted")
		}
		first, hello1, err := client.Start(b.ctx, a.card.Node)
		if err != nil {
			t.Fatal(err)
		}
		_, welcome1, err := server.AcceptHello(a.ctx, hello1)
		if err != nil {
			t.Fatal(err)
		}
		_, hello2, err := client.Start(b.ctx, a.card.Node)
		if err != nil {
			t.Fatal(err)
		}
		second, welcome2, err := server.AcceptHello(a.ctx, hello2)
		if err != nil {
			t.Fatal(err)
		}
		proof, _, err := first.AcceptWelcome(b.ctx, welcome1)
		if err != nil {
			t.Fatal(err)
		}
		proof.ReplyTo = welcome2.ID
		if _, err := second.AcceptProof(a.ctx, proof); err == nil {
			t.Fatal("proof from another handshake accepted")
		}
		timed, _, err := client.Start(b.ctx, a.card.Node)
		if err != nil {
			t.Fatal(err)
		}
		timed.started = timed.started.Add(-handshakeTTL)
		if _, _, err := timed.AcceptWelcome(b.ctx, welcome1); err == nil {
			t.Fatal("timed out handshake accepted")
		}
	})
}
