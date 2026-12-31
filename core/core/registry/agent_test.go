package registry_test

import (
	"errors"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/registry"
)

func agentFixture(id, name string) *fixture {
	f := newFixture(id)
	f.m.Operations = []string{name}
	f.m.Agent = &manifest.AgentManifest{
		Tools:  []manifest.AgentTool{{Operation: name, Category: "workspace", Exposure: "search", Skill: id, Requires: "remote.shell", Batch: true}},
		Skills: []manifest.AgentSkill{{ID: id, Summary: "读取", Instructions: "查看文件"}},
	}
	f.provision = func(h host.Host) error { return h.RegisterOp(def(name)) }
	return f
}

func TestAgentDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*manifest.AgentManifest)
		want   errs.Code
	}{
		{"foreign", func(a *manifest.AgentManifest) { a.Tools[0].Operation = "other.read" }, errs.InvalidInput},
		{"category", func(a *manifest.AgentManifest) { a.Tools[0].Category = "" }, errs.InvalidInput},
		{"exposure", func(a *manifest.AgentManifest) { a.Tools[0].Exposure = "hidden" }, errs.InvalidInput},
		{"requires", func(a *manifest.AgentManifest) { a.Tools[0].Requires = "bad capability" }, errs.InvalidInput},
		{"reference", func(a *manifest.AgentManifest) { a.Tools[0].Skill = "other" }, errs.InvalidInput},
		{"duplicate tool", func(a *manifest.AgentManifest) { a.Tools = append(a.Tools, a.Tools[0]) }, errs.Conflict},
		{"duplicate skill", func(a *manifest.AgentManifest) { a.Skills = append(a.Skills, a.Skills[0]) }, errs.Conflict},
		{"skill only", func(a *manifest.AgentManifest) { a.Tools = nil }, ""},
		{"tool only", func(a *manifest.AgentManifest) { a.Skills = nil; a.Tools[0].Skill = ""; a.Tools[0].Exposure = "basic" }, ""},
	} {
		m := agentFixture("demo", "files.read").m
		tc.change(m.Agent)
		if err := registry.ValidateManifests([]manifest.Manifest{m}, nil); code(err) != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestAgentNamesAcrossLoads(t *testing.T) {
	ctx, _, _, r := runtime(t, registry.Options{})
	a := agentFixture("first", "files.read_text")
	b := agentFixture("second", "files_read.text")
	if err := registry.ValidateManifests([]manifest.Manifest{a.m, b.m}, nil); code(err) != errs.Conflict {
		t.Fatalf("工具外部名称冲突: %v", err)
	}
	if err := r.Load(ctx, a); err != nil {
		t.Fatal(err)
	}
	a.m.Agent.Tools[0].Operation = "changed.name"
	a.m.Agent.Skills[0].ID = "changed"
	if err := r.Load(ctx, b); code(err) != errs.Conflict {
		t.Fatalf("工具名称被改写: %v", err)
	}
	c := newFixture("third")
	c.m.Agent = &manifest.AgentManifest{Skills: []manifest.AgentSkill{{ID: "first", Summary: "读", Instructions: "读取"}}}
	if err := r.Load(ctx, c); code(err) != errs.Conflict {
		t.Fatalf("技能名称被改写: %v", err)
	}
}

func TestAgentRegisteredOperation(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*op.Def)
	}{
		{"internal", "agent_operation_internal", func(d *op.Def) { d.Visibility = op.VisInternal }},
		{"work", "invalid_agent_batch", func(d *op.Def) { d.Mode = op.ModeWork }},
		{"keyed", "invalid_agent_batch", func(d *op.Def) { d.Idempotency = op.IdemKeyed }},
	} {
		ctx, _, _, r := runtime(t, registry.Options{})
		f := agentFixture(tc.name, "files.read")
		d := def("files.read")
		tc.change(&d)
		f.provision = func(h host.Host) error { return h.RegisterOp(d) }
		var standard *errs.Error
		if err := r.Load(ctx, f); !errors.As(err, &standard) || standard.Reason != tc.reason {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
