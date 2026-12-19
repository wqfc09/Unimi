package transport

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// Scheme identifies a transport route. Route names are stable contract
// values; their implementations are supplied by plugins.
type Scheme string

const (
	SchemeDirect     Scheme = "direct"
	SchemeTailscale  Scheme = "tailscale"
	SchemeCloudflare Scheme = "cloudflare"
)

// StreamMode identifies the application stream carried by a route. Network
// schemes (direct/tailscale/cloudflare) and stream modes are independent: the
// same route provider may expose a WebSocket and an explicitly requested SSE
// endpoint.
type StreamMode string

const (
	StreamWebSocket StreamMode = "websocket"
	StreamSSE       StreamMode = "sse"
)

// RouteSelectionPolicy controls protocol preference without changing the
// existing SelectRoute API. WebSocket is the default; SSE is never selected
// unless explicitly required or permitted as a pre-connect fallback.
type RouteSelectionPolicy struct {
	RequireSSE       bool
	AllowSSEFallback bool
}

// RouteCandidate is one endpoint offered by one transport provider.
type RouteCandidate struct {
	Provider Transport
	Endpoint Endpoint
	Priority int
	// Mode defaults to StreamWebSocket for backwards compatibility.
	Mode StreamMode
}

type RouteStatus string

const (
	RouteReady       RouteStatus = "ready"
	RouteDegraded    RouteStatus = "degraded"
	RouteUnavailable RouteStatus = "unavailable"
)

// RouteHealth is a probe observation, not a node authorization decision.
type RouteHealth struct {
	Scheme    Scheme        `json:"scheme"`
	Endpoint  Endpoint      `json:"endpoint"`
	Status    RouteStatus   `json:"status"`
	Reachable bool          `json:"reachable"`
	RTT       time.Duration `json:"rtt,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	CheckedAt time.Time     `json:"checked_at"`
}

type RouteSelection struct {
	Candidate RouteCandidate
	Health    RouteHealth
}

func candidateMode(candidate RouteCandidate) (StreamMode, error) {
	if candidate.Mode == "" {
		return StreamWebSocket, nil
	}
	if candidate.Mode != StreamWebSocket && candidate.Mode != StreamSSE {
		return "", invalidRoute("route_stream_mode_invalid")
	}
	return candidate.Mode, nil
}

// RouteError keeps route failures machine-readable without coupling the
// contract package to Core's error implementation.
type RouteError struct {
	Code   string
	Reason string
	Scheme Scheme
}

func (e *RouteError) Error() string {
	if e.Scheme == "" {
		return e.Reason
	}
	return fmt.Sprintf("%s: %s", e.Scheme, e.Reason)
}

func unavailableRoute(scheme Scheme, reason string) *RouteError {
	return &RouteError{Code: "unavailable", Reason: reason, Scheme: scheme}
}

func invalidRoute(reason string) *RouteError {
	return &RouteError{Code: "invalid_input", Reason: reason}
}

// ProbeRoute converts a plugin's Quality result into the common health view.
// A failed probe is an unavailable observation, not a protocol panic.
func ProbeRoute(ctx context.Context, candidate RouteCandidate) (RouteHealth, error) {
	if candidate.Provider == nil {
		return RouteHealth{}, invalidRoute("route_provider_required")
	}
	if candidate.Endpoint.Scheme == "" || Scheme(candidate.Endpoint.Scheme) != Scheme(candidate.Provider.Scheme()) {
		return RouteHealth{}, invalidRoute("route_scheme_mismatch")
	}
	started := time.Now()
	quality, err := candidate.Provider.Probe(ctx, candidate.Endpoint)
	health := RouteHealth{Scheme: Scheme(candidate.Endpoint.Scheme), Endpoint: candidate.Endpoint, CheckedAt: time.Now(), Reachable: quality.Reachable, RTT: quality.RTT, Status: RouteReady, Reason: quality.Reason}
	if err != nil || !quality.Reachable {
		health.Status = RouteUnavailable
		if health.Reason == "" {
			health.Reason = "route_probe_failed"
		}
		if health.RTT == 0 {
			health.RTT = time.Since(started)
		}
		return health, nil
	}
	if quality.Reason != "" {
		health.Status = RouteDegraded
	}
	return health, nil
}

// SelectRoute probes candidates in priority order and returns the first
// reachable route. It never silently falls back after a write has started;
// callers must invoke FailoverRoute only after querying the original op.
func SelectRoute(ctx context.Context, candidates []RouteCandidate) (RouteSelection, error) {
	return SelectRouteWithPolicy(ctx, candidates, RouteSelectionPolicy{})
}

// SelectRouteWithPolicy probes WebSocket candidates first. SSE candidates are
// considered only when RequireSSE is set or every WebSocket candidate failed
// and AllowSSEFallback is true. This policy applies only while establishing a
// connection; it must not be used to replay a write after a disconnect.
func SelectRouteWithPolicy(ctx context.Context, candidates []RouteCandidate, policy RouteSelectionPolicy) (RouteSelection, error) {
	ordered := append([]RouteCandidate(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Priority < ordered[j].Priority })
	if policy.RequireSSE {
		return probeRouteMode(ctx, ordered, StreamSSE)
	}
	selected, websocketErr := probeRouteMode(ctx, ordered, StreamWebSocket)
	if websocketErr == nil {
		return selected, nil
	}
	if policy.AllowSSEFallback {
		return probeRouteMode(ctx, ordered, StreamSSE)
	}
	return RouteSelection{}, websocketErr
}

func probeRouteMode(ctx context.Context, ordered []RouteCandidate, mode StreamMode) (RouteSelection, error) {
	seen := false
	var firstErr error
	for _, candidate := range ordered {
		modeForCandidate, err := candidateMode(candidate)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if modeForCandidate != mode {
			continue
		}
		seen = true
		health, err := ProbeRoute(ctx, candidate)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if health.Reachable {
			return RouteSelection{Candidate: candidate, Health: health}, nil
		}
	}
	if !seen {
		if firstErr != nil {
			return RouteSelection{}, firstErr
		}
		return RouteSelection{}, unavailableRoute(Scheme(mode), "route_mode_unavailable")
	}
	if firstErr != nil {
		return RouteSelection{}, firstErr
	}
	return RouteSelection{}, unavailableRoute("", "route_unavailable")
}

// FailoverRoute excludes the failed endpoint and probes the remaining routes.
// It returns unavailable when no alternate route is ready.
func FailoverRoute(ctx context.Context, failed RouteSelection, candidates []RouteCandidate) (RouteSelection, error) {
	return FailoverRouteWithPolicy(ctx, failed, candidates, RouteSelectionPolicy{})
}

func FailoverRouteWithPolicy(ctx context.Context, failed RouteSelection, candidates []RouteCandidate, policy RouteSelectionPolicy) (RouteSelection, error) {
	remaining := make([]RouteCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.Endpoint.Scheme == failed.Candidate.Endpoint.Scheme && candidate.Endpoint.Address == failed.Candidate.Endpoint.Address {
			continue
		}
		remaining = append(remaining, candidate)
	}
	return SelectRouteWithPolicy(ctx, remaining, policy)
}
