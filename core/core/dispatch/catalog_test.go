package dispatch_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/authz"
)

func TestCatalogUsesCurrentIdentityAndLoadedOperations(t *testing.T) {
	d, _, _, owner := setup(t)
	for _, name := range []string{"example.read", "example.write", "example.internal"} {
		risk := op.RiskRead
		if name == "example.write" {
			risk = op.RiskWrite
		}
		def := definition(name, risk, func(context.Context, any, host.WorkHandle) (any, error) { return nil, nil })
		if name == "example.internal" {
			def.Visibility = op.VisInternal
		}
		if err := d.Register("example", def); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Publish("core", d.CatalogDefinitions(), nil); err != nil {
		t.Fatal(err)
	}
	other := authz.WithPrincipal(owner, authz.Principal{ID: "prn_read", Access: authz.Access{ReadOnly: true}})
	if result := d.Call(other, op.Request{Name: "tools.search", Args: json.RawMessage(`{"query":"example"}`)}); result.Err == nil || result.Err.Code != errs.PermissionDenied || result.Data != nil {
		t.Fatalf("ungranted principal could discover tools: %+v", result)
	}
	p := authz.Identity(owner)
	p.Access.ReadOnly = true
	readOnly := authz.WithPrincipal(owner, p)
	for _, caller := range []struct {
		ctx   context.Context
		count int
	}{{owner, 2}, {readOnly, 1}} {
		result := d.Call(caller.ctx, op.Request{Name: "tools.search", Args: json.RawMessage(`{"query":"example"}`)})
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		entries := result.Data.([]op.Description)
		if len(entries) != caller.count {
			t.Fatalf("entries=%+v", entries)
		}
		data, _ := json.Marshal(entries)
		if strings.Contains(string(data), "internal") || strings.Contains(string(data), "Handler") || strings.Contains(string(data), "Resource\"") {
			t.Fatalf("private metadata escaped: %s", data)
		}
	}
	denied := d.Call(readOnly, op.Request{Name: "example.write"})
	if denied.Err == nil || denied.Err.Code != errs.PermissionDenied {
		t.Fatalf("discovery bypassed invocation authorization: %+v", denied)
	}
	internal := d.Call(owner, op.Request{Name: "example.internal"})
	if internal.Err == nil || internal.Err.Reason != "internal_operation" {
		t.Fatalf("internal operation became public: %+v", internal)
	}
	d.Unregister("example")
	result := d.Call(owner, op.Request{Name: "tools.search", Args: json.RawMessage(`{"query":"example"}`)})
	if result.Err != nil || len(result.Data.([]op.Description)) != 0 {
		t.Fatalf("unloaded operations remain visible: %+v", result)
	}
}

func TestCatalogPublishesInputConstraintsWithoutGrantingResourceAccess(t *testing.T) {
	d, _, _, owner := setup(t)
	type input struct {
		Path  string `json:"path" doc:"根目录内路径" min:"1"`
		Depth int    `json:"depth,omitempty" min:"1" max:"4" default:"2"`
	}
	def := definition("example.read", op.RiskRead, func(context.Context, any, host.WorkHandle) (any, error) { return nil, nil })
	def.Input = input{}
	def.Resource = func(args any) []string { return []string{args.(input).Path} }
	if err := d.Register("example", def); err != nil {
		t.Fatal(err)
	}
	if err := d.Publish("core", d.CatalogDefinitions(), nil); err != nil {
		t.Fatal(err)
	}
	result := d.Call(owner, op.Request{Name: "tools.search", Args: json.RawMessage(`{"query":"example.read"}`)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	entries := result.Data.([]op.Description)
	if len(entries) != 1 || !entries[0].InvocationCheckNeeded || !entries[0].ResourceCheckNeeded {
		t.Fatalf("resource authorization claim: %+v", entries)
	}
	properties := entries[0].InputSchema["properties"].(map[string]any)
	path := properties["path"].(map[string]any)
	depth := properties["depth"].(map[string]any)
	if path["description"] != "根目录内路径" || path["minLength"] != float64(1) || depth["default"] != float64(2) || depth["maximum"] != float64(4) {
		t.Fatalf("input constraints lost: %+v", properties)
	}
	invalid := d.Call(owner, op.Request{Name: "example.read", Args: json.RawMessage(`{"path":"a","depth":5}`)})
	if invalid.Err == nil || invalid.Err.Reason != "out_of_range" {
		t.Fatalf("discovered input did not reach normal validation: %+v", invalid)
	}
}
