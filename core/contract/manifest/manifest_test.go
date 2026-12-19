package manifest_test

import (
	"encoding/json"
	"testing"

	"github.com/wqfc09/unimi/core/contract/manifest"
)

func TestProvisionWireShapes(t *testing.T) {
	for _, tt := range []struct {
		input string
		multi bool
	}{{`"1"`, false}, {`{"version":"1","multi":true,"future":true}`, true}} {
		var p manifest.Provision
		if err := json.Unmarshal([]byte(tt.input), &p); err != nil {
			t.Fatal(err)
		}
		if p.Version != "1" || p.Multi != tt.multi {
			t.Fatalf("角色声明解析错误：%+v", p)
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var back manifest.Provision
		if err = json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if p != back {
			t.Fatal("角色声明往返改变")
		}
	}
}

func TestManifestCategoryAndTierAreOptionalAndStable(t *testing.T) {
	m := manifest.Manifest{ID: "files", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin, Category: manifest.CategoryStorage, Tier: manifest.TierL2}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) == "" || !json.Valid(b) {
		t.Fatalf("manifest did not encode: %s", b)
	}
	var back manifest.Manifest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Category != manifest.CategoryStorage || back.Tier != manifest.TierL2 {
		t.Fatalf("metadata round trip changed: %+v", back)
	}
	legacy, err := json.Marshal(manifest.Manifest{ID: "legacy", Version: "0.1.0", Contract: manifest.ContractMajor, Kind: manifest.Builtin})
	if err != nil || string(legacy) == "" {
		t.Fatalf("legacy manifest encoding failed: %v", err)
	}
	if string(legacy) != `{"id":"legacy","version":"0.1.0","contract":"1","kind":"builtin","external":null}` {
		t.Fatalf("optional metadata changed legacy wire shape: %s", legacy)
	}
}
