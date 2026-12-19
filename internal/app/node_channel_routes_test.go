package app

import (
	"reflect"
	"testing"
)

func TestOrderedPeerRoutesKeepsPrimaryAndDeduplicatesFallbacks(t *testing.T) {
	got := orderedPeerRoutes("wss://primary/node", []string{
		"wss://primary/node",
		"wss://tailscale/node",
		"wss://tailscale/node",
		"",
		"wss://public/node",
	})
	want := []string{"wss://primary/node", "wss://tailscale/node", "wss://public/node"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ordered routes = %#v, want %#v", got, want)
	}
}

func TestOrderedPeerRoutesSupportsCandidateOnlyRoute(t *testing.T) {
	got := orderedPeerRoutes("", []string{"wss://tailscale/node", "wss://public/node"})
	want := []string{"wss://tailscale/node", "wss://public/node"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidate-only routes = %#v, want %#v", got, want)
	}
}
