package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
)

// PluginView is the safe plugin projection consumed by Dashboard and MCP.
// It deliberately excludes SecretRefs, external commands and provider objects.
// A plugin can expose capabilities and declarations without giving the UI a
// way to infer permission or execute an operation directly.
type PluginView struct {
	ID           string                        `json:"id"`
	Version      string                        `json:"version"`
	Label        string                        `json:"label,omitempty"`
	Category     manifest.PluginCategory       `json:"category,omitempty"`
	Tier         manifest.PluginTier           `json:"tier,omitempty"`
	State        string                        `json:"state"`
	Capabilities []host.Capability             `json:"capabilities"`
	Requires     map[string]string             `json:"requires,omitempty"`
	Optional     map[string]string             `json:"optional,omitempty"`
	Provides     map[string]manifest.Provision `json:"provides,omitempty"`
	Operations   []string                      `json:"operations,omitempty"`
	Events       []string                      `json:"events,omitempty"`
	Contributes  map[string][]string           `json:"contributes,omitempty"`
}

// CompositionNodeView is the frontend-safe graph projection of a loaded
// plugin or role. It contains declarations only; authorization and provider
// selection still go through Core operations.
type CompositionNodeView struct {
	ID           string                  `json:"id"`
	Kind         string                  `json:"kind"`
	Owner        string                  `json:"owner,omitempty"`
	Extension    string                  `json:"extension,omitempty"`
	Provider     string                  `json:"provider,omitempty"`
	Category     manifest.PluginCategory `json:"category,omitempty"`
	Tier         manifest.PluginTier     `json:"tier,omitempty"`
	Requires     []CompositionRefView    `json:"requires,omitempty"`
	Optional     []CompositionRefView    `json:"optional,omitempty"`
	Capabilities []string                `json:"capabilities,omitempty"`
	State        string                  `json:"state"`
}

// CompositionRefView identifies a role declaration without exposing a
// provider's private implementation details.
type CompositionRefView struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Version string `json:"version,omitempty"`
}

// CompositionEdgeView makes dependency direction explicit to the UI. The
// graph is descriptive and never grants access or changes load order.
type CompositionEdgeView struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// CompositionContributionView describes one lifecycle contribution. Multiple
// plugins may appear under the same point; order is the declared order within
// that plugin, while the graph itself is sorted deterministically by plugin ID.
type CompositionContributionView struct {
	PluginID  string `json:"plugin_id"`
	Point     string `json:"point"`
	Operation string `json:"operation"`
	Order     int    `json:"order"`
}

// CompositionUIContributionView is the safe, display-oriented UI contract.
// Metadata is copied so callers cannot mutate registry state.
type CompositionUIContributionView struct {
	ID        string            `json:"id"`
	PluginID  string            `json:"plugin_id"`
	Extension string            `json:"extension"`
	Owner     string            `json:"owner"`
	Provider  string            `json:"provider"`
	Entry     string            `json:"entry"`
	Requires  []string          `json:"requires,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// CompositionGraphView is a read-only projection for the frontend's plugin
// and dependency views. UI resources (Manifest.ui) are intentionally absent
// until their contract is decoded by Core; lifecycle contributions remain
// visible through Contributions.
type CompositionGraphView struct {
	GraphVersion  string                                   `json:"graph_version"`
	Nodes         []CompositionNodeView                    `json:"nodes"`
	Edges         []CompositionEdgeView                    `json:"edges"`
	Contributions map[string][]CompositionContributionView `json:"contributions,omitempty"`
	UI            []CompositionUIContributionView          `json:"ui,omitempty"`
}

// PluginCatalog returns a deterministic, frontend-safe view of loaded plugins.
// The view is metadata only: callers must still use the operation dispatcher
// for actions and may not infer authorization from State or Capabilities.
func (r *Registry) PluginCatalog() []PluginView {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]string, 0, len(r.loaded))
	for id := range r.loaded {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	views := make([]PluginView, 0, len(ids))
	for _, id := range ids {
		item := r.loaded[id]
		m := item.host.manifest
		caps := cloneCapabilities(item.capabilities)
		state := "ready"
		for _, cap := range caps {
			if !cap.Ready {
				state = "degraded"
				break
			}
		}
		views = append(views, PluginView{
			ID: id, Version: m.Version, Label: m.Label, Category: m.Category, Tier: m.Tier,
			State: state, Capabilities: caps,
			Requires: cloneStringMap(m.Requires), Optional: cloneStringMap(m.Optional),
			Provides: cloneProvisionMap(m.Provides), Operations: append([]string(nil), m.Operations...),
			Events: append([]string(nil), m.Events...), Contributes: cloneStringSlices(m.Contributes),
		})
	}
	return views
}

// CompositionGraph returns a deterministic, frontend-safe projection of
// loaded plugin role dependencies and lifecycle contributions. It deliberately
// does not decode or expose SecretRefs, external commands, provider objects or
// future UI resource entries.
func (r *Registry) CompositionGraph() CompositionGraphView {
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := make([]string, 0, len(r.loaded))
	for id := range r.loaded {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	graph := CompositionGraphView{
		Nodes:         make([]CompositionNodeView, 0, len(ids)),
		Edges:         nil,
		Contributions: map[string][]CompositionContributionView{},
		UI:            nil,
	}
	roleNodes := map[string]struct{}{}
	for _, id := range ids {
		item := r.loaded[id]
		m := item.host.manifest
		caps := cloneCapabilities(item.capabilities)
		capNames := make([]string, 0, len(caps))
		for _, cap := range caps {
			capNames = append(capNames, cap.Name)
		}
		sort.Strings(capNames)
		node := CompositionNodeView{ID: "plugin:" + id, Kind: "plugin", Owner: id, Provider: id, Category: m.Category, Tier: m.Tier, Capabilities: capNames, State: "selected"}
		for role, version := range m.Requires {
			roleID := compositionRoleID(role, version)
			node.Requires = append(node.Requires, CompositionRefView{ID: roleID, Kind: "role", Version: version})
			roleNodes[roleID] = struct{}{}
			graph.Edges = append(graph.Edges, CompositionEdgeView{From: node.ID, To: roleID, Kind: "requires"})
		}
		for role, version := range m.Optional {
			roleID := compositionRoleID(role, version)
			node.Optional = append(node.Optional, CompositionRefView{ID: roleID, Kind: "role", Version: version})
			roleNodes[roleID] = struct{}{}
			graph.Edges = append(graph.Edges, CompositionEdgeView{From: node.ID, To: roleID, Kind: "optional"})
		}
		for role, provision := range m.Provides {
			roleID := compositionRoleID(role, provision.Version)
			roleNodes[roleID] = struct{}{}
			graph.Edges = append(graph.Edges, CompositionEdgeView{From: node.ID, To: roleID, Kind: "provides"})
		}
		sort.Slice(node.Requires, func(i, j int) bool { return node.Requires[i].ID < node.Requires[j].ID })
		sort.Slice(node.Optional, func(i, j int) bool { return node.Optional[i].ID < node.Optional[j].ID })
		graph.Nodes = append(graph.Nodes, node)
		points := make([]string, 0, len(m.Contributes))
		for point := range m.Contributes {
			points = append(points, point)
		}
		sort.Strings(points)
		for _, point := range points {
			for order, operation := range m.Contributes[point] {
				graph.Contributions[point] = append(graph.Contributions[point], CompositionContributionView{PluginID: id, Point: point, Operation: operation, Order: order})
			}
		}
		if m.UI != nil {
			for _, c := range m.UI.Contributions {
				uiID := "ui:" + id + "/" + c.ID
				node := CompositionNodeView{ID: uiID, Kind: "ui", Owner: c.Owner, Extension: c.Extension, Provider: c.Provider, State: "selected"}
				for _, req := range c.Requires {
					node.Requires = append(node.Requires, CompositionRefView{ID: req, Kind: "ui_requirement"})
				}
				sort.Slice(node.Requires, func(i, j int) bool { return node.Requires[i].ID < node.Requires[j].ID })
				graph.Nodes = append(graph.Nodes, node)
				graph.Edges = append(graph.Edges, CompositionEdgeView{From: uiID, To: "plugin:" + id, Kind: "owns"})
				for _, req := range c.Requires {
					graph.Edges = append(graph.Edges, CompositionEdgeView{From: uiID, To: req, Kind: "requires"})
				}
				graph.UI = append(graph.UI, CompositionUIContributionView{ID: c.ID, PluginID: id, Extension: c.Extension, Owner: c.Owner, Provider: c.Provider, Entry: c.Entry, Requires: append([]string(nil), c.Requires...), Conflicts: append([]string(nil), c.Conflicts...), Metadata: cloneStringMap(c.Metadata)})
			}
		}
	}
	for roleID := range roleNodes {
		provider := compositionProvider(roleID, r.options.RoleProviders)
		state := "candidate"
		if provider != "" {
			state = "selected"
		}
		graph.Nodes = append(graph.Nodes, CompositionNodeView{ID: roleID, Kind: "role", Provider: provider, State: state})
	}
	sort.Slice(graph.Nodes, func(i, j int) bool { return graph.Nodes[i].ID < graph.Nodes[j].ID })
	sort.Slice(graph.Edges, func(i, j int) bool {
		if graph.Edges[i].From != graph.Edges[j].From {
			return graph.Edges[i].From < graph.Edges[j].From
		}
		if graph.Edges[i].To != graph.Edges[j].To {
			return graph.Edges[i].To < graph.Edges[j].To
		}
		return graph.Edges[i].Kind < graph.Edges[j].Kind
	})
	for point := range graph.Contributions {
		sort.Slice(graph.Contributions[point], func(i, j int) bool {
			a, b := graph.Contributions[point][i], graph.Contributions[point][j]
			if a.PluginID != b.PluginID {
				return a.PluginID < b.PluginID
			}
			return a.Order < b.Order
		})
	}
	sort.Slice(graph.UI, func(i, j int) bool {
		if graph.UI[i].PluginID != graph.UI[j].PluginID {
			return graph.UI[i].PluginID < graph.UI[j].PluginID
		}
		return graph.UI[i].ID < graph.UI[j].ID
	})
	graph.GraphVersion = compositionGraphVersion(graph)
	return graph
}

func compositionRoleID(role, version string) string {
	return "role:" + role + "@" + version
}

func compositionProvider(roleID string, providers map[string]string) string {
	const prefix = "role:"
	if len(providers) == 0 || len(roleID) <= len(prefix) || roleID[:len(prefix)] != prefix {
		return ""
	}
	role := roleID[len(prefix):]
	for i := len(role) - 1; i >= 0; i-- {
		if role[i] == '@' {
			if provider := providers[role[:i]]; provider != "" {
				return provider
			}
			break
		}
	}
	return ""
}

func compositionGraphVersion(graph CompositionGraphView) string {
	graph.GraphVersion = ""
	b, err := json.Marshal(graph)
	if err != nil {
		return "sha256:unavailable"
	}
	digest := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func cloneCapabilities(in []host.Capability) []host.Capability {
	if len(in) == 0 {
		return nil
	}
	out := make([]host.Capability, len(in))
	for i, cap := range in {
		out[i] = cap
		if cap.Fix != nil {
			fix := *cap.Fix
			if cap.Fix.Args != nil {
				fix.Args = make(map[string]any, len(cap.Fix.Args))
				for key, value := range cap.Fix.Args {
					fix.Args[key] = value
				}
			}
			out[i].Fix = &fix
		}
	}
	return out
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneProvisionMap(in map[string]manifest.Provision) map[string]manifest.Provision {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]manifest.Provision, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneStringSlices(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, values := range in {
		out[key] = append([]string(nil), values...)
	}
	return out
}
