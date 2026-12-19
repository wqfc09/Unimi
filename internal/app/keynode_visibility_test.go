package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/config"
)

func TestKeynodeDirectoryStaysOutsideWorkspace(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	existingVault := filepath.Join(workspace, ".unimi-keys")
	if err := os.Mkdir(existingVault, 0700); err != nil {
		t.Fatal(err)
	}
	linkedVault := filepath.Join(workspace, ".keys-link")
	if err := os.Symlink(existingVault, linkedVault); err != nil {
		t.Fatal(err)
	}
	outsideParent := filepath.Join(root, "outside")
	if err := os.Mkdir(outsideParent, 0700); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name      string
		directory string
		wantError string
	}{
		{name: "existing directory", directory: existingVault, wantError: "keynode_directory_in_workspace"},
		{name: "not yet created nested directory", directory: filepath.Join(workspace, ".new-keys", "vault"), wantError: "keynode_directory_in_workspace"},
		{name: "symlink to project directory", directory: linkedVault, wantError: "keynode_directory_in_workspace"},
		{name: "external directory", directory: filepath.Join(outsideParent, "vault")},
	} {
		t.Run(test.name, func(t *testing.T) {
			parameters, err := json.Marshal(map[string]string{"directory": test.directory})
			if err != nil {
				t.Fatal(err)
			}
			values := config.Values{
				Plugins: config.Plugins{Enabled: []string{"files", "keynode"}},
				Plugin:  map[string]json.RawMessage{"keynode": parameters},
			}
			err = validatePlugins(values, workspace)
			if test.wantError != "" {
				if errs.Normalize(err).Reason != test.wantError {
					t.Fatalf("vault directory visibility was not rejected: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("external vault directory was rejected: %v", err)
			}
		})
	}
}
