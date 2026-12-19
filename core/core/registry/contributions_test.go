package registry_test

import (
	"context"
	"sync"
	"testing"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/registry"
)

type contributionFixture struct {
	m     manifest.Manifest
	mu    sync.Mutex
	order []string
}

func (f *contributionFixture) Manifest() manifest.Manifest { return f.m }
func (*contributionFixture) Capabilities() []host.Capability {
	return []host.Capability{{Name: "contribution", Ready: true}}
}
func (*contributionFixture) Close(context.Context) error { return nil }

func (f *contributionFixture) Provision(ctx context.Context, h host.Host) error {
	for _, name := range f.m.Operations {
		name := name
		if err := h.RegisterOp(op.Def{
			Name:        name,
			Summary:     "测试贡献点操作",
			Risk:        op.RiskRead,
			Mode:        op.ModeSync,
			Idempotency: op.IdemNatural,
			Visibility:  op.VisInternal,
			Input:       struct{}{},
			Output:      struct{}{},
			Handler: func(context.Context, any, host.WorkHandle) (any, error) {
				f.mu.Lock()
				f.order = append(f.order, name)
				f.mu.Unlock()
				return name, nil
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func TestContributeUsesManifestOrderAndGlobalLimit(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	one := &contributionFixture{m: manifest.Manifest{ID: "contrib-one", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin}}
	one.m.Operations = []string{"contrib_one.first", "contrib_one.second"}
	one.m.Contributes = map[string][]string{string(manifest.ContributionBrief): {"contrib_one.first", "contrib_one.second"}}
	two := &contributionFixture{m: manifest.Manifest{ID: "contrib-two", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin}}
	two.m.Operations = []string{"contrib_two.only"}
	two.m.Contributes = map[string][]string{string(manifest.ContributionBrief): {"contrib_two.only"}}
	if err := r.Load(ctx, one, two); err != nil {
		t.Fatal(err)
	}
	results := r.Contribute(ctx, string(manifest.ContributionBrief), map[string]string{"workspace": "ws_fixture"})
	if len(results) != 2 {
		t.Fatalf("贡献点没有限制为两条: %+v", results)
	}
	one.mu.Lock()
	got := append([]string(nil), one.order...)
	one.mu.Unlock()
	if len(got) != 2 || got[0] != "contrib_one.first" || got[1] != "contrib_one.second" {
		t.Fatalf("贡献点顺序错误: %v", got)
	}
	if results[0].Err != nil || results[1].Err != nil {
		t.Fatalf("成功贡献被跳过: %+v", results)
	}
}

func TestContributeRejectsUndeclaredPointAndInvalidManifest(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	plugin := &contributionFixture{m: manifest.Manifest{ID: "contrib-invalid", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin}}
	plugin.m.Operations = []string{"contrib_invalid.callback"}
	plugin.m.Contributes = map[string][]string{"unknown": {"contrib_invalid.callback"}}
	if err := r.Load(ctx, plugin); err == nil || code(err) == "" {
		t.Fatalf("未知贡献点未拒绝: %v", err)
	}
	if got := r.Contribute(ctx, "unknown", nil); got != nil {
		t.Fatalf("未知贡献点不应被执行: %+v", got)
	}
}
