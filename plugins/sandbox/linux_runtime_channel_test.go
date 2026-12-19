package sandbox

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

func TestLinuxRuntimeChannelPrivateState(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "unimi-runtime-unit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	channel, err := newLinuxRuntimeChannel(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer channel.close()
	access, err := channel.access()
	if err != nil || len(access.Token) != 64 || access.CoreSocket != channel.coreSocket || access.State.WorkerReady {
		t.Fatal("new runtime channel did not provide private, unpaired in-memory access")
	}
	for _, path := range []string{channel.coreSocket, channel.workerSocket} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("runtime socket permissions invalid: %s %v", path, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil || bytes.Contains(data, []byte(access.Token)) {
				t.Fatal("runtime credential must not appear in a regular control file")
			}
		}
	}
	for _, key := range []string{linuxRuntimeSocketEnv, linuxRuntimeTokenEnv, linuxScopeSocketEnv, linuxScopeHelperEnv} {
		if _, err := channel.arguments(nil, map[string]string{key: "caller-value"}); err == nil {
			t.Fatalf("reserved environment accepted: %s", key)
		}
	}
	channel.close()
	if _, err := channel.access(); err == nil {
		t.Fatal("closed runtime channel returned usable credentials")
	}
	for _, path := range []string{channel.coreSocket, channel.workerSocket} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("closed runtime socket remains: %s %v", path, err)
		}
	}
}

func TestLinuxRuntimeReservedViews(t *testing.T) {
	for _, view := range []role.View{
		{ReadOnly: []string{"/run"}},
		{ReadWrite: []string{linuxRuntimeRoot}},
		{Hidden: []string{linuxRuntimeSocket}},
	} {
		if err := validateLinuxRuntimeView(view); err == nil {
			t.Fatalf("runtime reserved path overlap accepted: %+v", view)
		}
	}
	if err := validateLinuxRuntimeView(role.View{ReadOnly: []string{"/run/user"}, ReadWrite: []string{"/work"}}); err != nil {
		t.Fatal(err)
	}
}
