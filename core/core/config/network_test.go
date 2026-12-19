package config_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/config"
)

const nodeHeader = "[node]\nid='node_test'\nprofile='minimal'\nlisten='unix'\n"

func TestListenDefaultsOnlyWhenTablePresent(t *testing.T) {
	absent, err := config.Parse([]byte(nodeHeader))
	if err != nil {
		t.Fatal(err)
	}
	if absent.Values().Listen != (config.Listen{}) {
		t.Fatalf("missing [listen] opened ports: %+v", absent.Values().Listen)
	}
	present, err := config.Parse([]byte(nodeHeader + "[listen]\npeer=''\npublic_url='https://unimi.example.com'\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := config.Listen{Peer: "", Client: config.DefaultClientListen, PublicURL: "https://unimi.example.com"}
	if present.Values().Listen != want {
		t.Fatalf("listen = %+v", present.Values().Listen)
	}
}

func TestListenAndPeersValidation(t *testing.T) {
	for _, item := range []struct {
		body, field, reason string
	}{
		{"[listen]\nclient='0.0.0.0:17430'\n", "listen.client", "client_loopback_required"},
		{"[listen]\nclient='localhost:17430'\n", "listen.client", "client_loopback_required"},
		{"[listen]\npeer='nas:17420'\n", "listen.peer", "invalid_listen_address"},
		{"[listen]\npublic_url='http://unimi.example.com'\n", "listen.public_url", "invalid_public_url"},
		{"[listen]\npublic_url='https://u.example.com/x'\n", "listen.public_url", "invalid_public_url"},
		{"[[peers]]\nnode='node_test'\nroute='direct'\nurl='wss://a:1/node'\n", "peers[0].node", "invalid_config_value"},
		{"[[peers]]\nnode='node_nas'\nroute='cloudflare'\nurl='wss://a:1/node'\n", "peers[0].route", "unsupported_config_value"},
		{"[[peers]]\nnode='node_nas'\nroute='direct'\nurl='https://a:1/node'\n", "peers[0].url", "invalid_config_value"},
		{"[[peers]]\nnode='node_nas'\nroute='direct'\nurl='wss://a:1/node'\n[[peers]]\nnode='node_nas'\nroute='direct'\nurl='wss://a:1/node'\n", "peers[1]", "invalid_config_value"},
	} {
		_, err := config.Parse([]byte(nodeHeader + item.body))
		var standard *errs.Error
		if !errors.As(err, &standard) || standard.Reason != item.reason || standard.Details["field"] != item.field {
			t.Fatalf("%q: err = %v (%+v)", item.body, err, standard)
		}
	}
	// 节点面可以监听非回环地址（0097：握手前限速，身份靠签名握手）。
	if _, err := config.Parse([]byte(nodeHeader + "[listen]\npeer='0.0.0.0:17420'\nclient='[::1]:17430'\n")); err != nil {
		t.Fatal(err)
	}
}

func TestPeerCandidatesOrderedByPriority(t *testing.T) {
	candidate, err := config.Parse([]byte(nodeHeader + strings.Join([]string{
		"[[peers]]\nnode='node_nas'\nroute='direct'\nurl='wss://b:1/node'\npriority=20\n",
		"[[peers]]\nnode='node_nas'\nroute='direct'\nurl='wss://a:1/node'\npriority=10\n",
		"[[peers]]\nnode='node_vps'\nroute='direct'\nurl='wss://v:1/node'\n",
	}, "")))
	if err != nil {
		t.Fatal(err)
	}
	got := candidate.Values().PeerCandidates()
	want := map[string][]string{"node_nas": {"wss://a:1/node", "wss://b:1/node"}, "node_vps": {"wss://v:1/node"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates = %v", got)
	}
}

func TestNetworkChangesNeedRestartAndPersist(t *testing.T) {
	ctx, _, m, _ := setup(t)
	v := m.Snapshot().Values
	v.Listen = config.Listen{Client: config.DefaultClientListen}
	v.Peers = []config.PeerRoute{{Node: "node_nas", Route: "direct", URL: "wss://nas:17420/node", Priority: 1}}
	candidate, err := config.Checked(v)
	if err != nil {
		t.Fatal(err)
	}
	report, err := m.Test(candidate)
	if err != nil || strings.Join(report.NeedsRestart, ",") != "listen,peers" {
		t.Fatalf("report = %+v, %v", report, err)
	}
	active, err := m.ActivateStartup(ctx, candidate)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := m.Revision(ctx, active.Version)
	if err != nil || stored.Listen != v.Listen || !reflect.DeepEqual(stored.Peers, v.Peers) {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}
