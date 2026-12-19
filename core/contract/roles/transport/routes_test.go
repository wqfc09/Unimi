package transport

import (
	"context"
	"errors"
	"net"
	"testing"
)

type routeFixture struct {
	scheme    string
	reachable bool
	probeErr  bool
}

func (r routeFixture) Scheme() string                                { return r.scheme }
func (r routeFixture) Endpoints(context.Context) ([]Endpoint, error) { return nil, nil }
func (r routeFixture) Dial(context.Context, Endpoint) (net.Conn, error) {
	return nil, errors.New("fixture")
}
func (r routeFixture) Listen(context.Context) (net.Listener, error) {
	return nil, errors.New("fixture")
}
func (r routeFixture) Probe(context.Context, Endpoint) (Quality, error) {
	if r.probeErr {
		return Quality{}, errors.New("probe fixture")
	}
	return Quality{Reachable: r.reachable}, nil
}
func (r routeFixture) Properties() Properties { return Properties{Encrypted: true} }

func TestSelectRouteSkipsUnavailableAndUsesPriority(t *testing.T) {
	selected, err := SelectRoute(context.Background(), []RouteCandidate{
		{Provider: routeFixture{scheme: string(SchemeTailscale)}, Endpoint: Endpoint{Scheme: string(SchemeTailscale), Address: "ts"}, Priority: 0},
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "direct"}, Priority: 1},
	})
	if err != nil || selected.Candidate.Endpoint.Address != "direct" || selected.Health.Status != RouteReady {
		t.Fatalf("selection=%+v err=%v", selected, err)
	}
}

func TestFailoverExcludesFailedRoute(t *testing.T) {
	failed := RouteSelection{Candidate: RouteCandidate{Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "direct"}}}
	selected, err := FailoverRoute(context.Background(), failed, []RouteCandidate{
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: failed.Candidate.Endpoint},
		{Provider: routeFixture{scheme: string(SchemeCloudflare), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeCloudflare), Address: "cf"}, Priority: 1},
	})
	if err != nil || selected.Candidate.Endpoint.Address != "cf" {
		t.Fatalf("selection=%+v err=%v", selected, err)
	}
}

func TestSelectRouteReturnsUnavailable(t *testing.T) {
	_, err := SelectRoute(context.Background(), []RouteCandidate{{Provider: routeFixture{scheme: string(SchemeTailscale)}, Endpoint: Endpoint{Scheme: string(SchemeTailscale), Address: "ts"}}})
	var routeErr *RouteError
	if !errors.As(err, &routeErr) || routeErr.Code != "unavailable" || routeErr.Reason != "route_unavailable" {
		t.Fatalf("err=%v", err)
	}
}

func TestSelectRoutePrefersWebSocketAndDoesNotSilentlyUseSSE(t *testing.T) {
	selected, err := SelectRoute(context.Background(), []RouteCandidate{
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "sse"}, Priority: 0, Mode: StreamSSE},
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "ws"}, Priority: 10, Mode: StreamWebSocket},
	})
	if err != nil || selected.Candidate.Mode != StreamWebSocket || selected.Candidate.Endpoint.Address != "ws" {
		t.Fatalf("selection=%+v err=%v", selected, err)
	}
	_, err = SelectRoute(context.Background(), []RouteCandidate{{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "sse"}, Mode: StreamSSE}})
	var routeErr *RouteError
	if !errors.As(err, &routeErr) || routeErr.Reason != "route_mode_unavailable" || routeErr.Scheme != Scheme(StreamWebSocket) {
		t.Fatalf("err=%v", err)
	}
}

func TestSelectRouteAllowsSSEOnlyAsExplicitFallbackOrRequirement(t *testing.T) {
	candidates := []RouteCandidate{{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "sse"}, Mode: StreamSSE}}
	selected, err := SelectRouteWithPolicy(context.Background(), candidates, RouteSelectionPolicy{AllowSSEFallback: true})
	if err != nil || selected.Candidate.Mode != StreamSSE {
		t.Fatalf("fallback selection=%+v err=%v", selected, err)
	}
	selected, err = SelectRouteWithPolicy(context.Background(), candidates, RouteSelectionPolicy{RequireSSE: true})
	if err != nil || selected.Candidate.Mode != StreamSSE {
		t.Fatalf("required selection=%+v err=%v", selected, err)
	}
}

func TestSelectRouteContinuesAfterProbeError(t *testing.T) {
	selected, err := SelectRoute(context.Background(), []RouteCandidate{
		{Provider: routeFixture{scheme: string(SchemeDirect), probeErr: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "broken"}, Priority: 0},
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "healthy"}, Priority: 1},
	})
	if err != nil || selected.Candidate.Endpoint.Address != "healthy" {
		t.Fatalf("selection=%+v err=%v", selected, err)
	}
}

func TestSelectRouteFallsBackToSSEAfterAllWebSocketsFail(t *testing.T) {
	selected, err := SelectRouteWithPolicy(context.Background(), []RouteCandidate{
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: false}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "ws"}, Priority: 0},
		{Provider: routeFixture{scheme: string(SchemeDirect), reachable: true}, Endpoint: Endpoint{Scheme: string(SchemeDirect), Address: "sse"}, Priority: 1, Mode: StreamSSE},
	}, RouteSelectionPolicy{AllowSSEFallback: true})
	if err != nil || selected.Candidate.Mode != StreamSSE || selected.Candidate.Endpoint.Address != "sse" {
		t.Fatalf("selection=%+v err=%v", selected, err)
	}
}
