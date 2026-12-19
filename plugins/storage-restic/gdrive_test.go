package restic

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

func TestGDriveRepositoryRefAndServeArgs(t *testing.T) {
	c := GDriveConfig{Remote: "gdrive", Root: "/unimi/restic", Access: "append-only"}
	ref, err := c.RepositoryRef()
	if err != nil || ref != "rclone:gdrive:unimi/restic" {
		t.Fatalf("repository ref = %q, err = %v", ref, err)
	}
	args, err := RcloneServeResticArgs(c, "127.0.0.1:8181")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"serve", "restic", "gdrive:unimi/restic", "--addr", "127.0.0.1:8181", "--append-only"}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
	c.Access = "read"
	if _, err := RcloneServeResticArgs(c, "127.0.0.1:8181"); err == nil {
		t.Fatal("只读授权启动了可写服务")
	}
}

func TestGDriveRejectsTraversalAndMissingAppendOnly(t *testing.T) {
	for _, c := range []GDriveConfig{
		{Remote: "gdrive/other", Root: "unimi", Access: "read"},
		{Remote: "gdrive:other", Root: "unimi", Access: "read"},
		{Remote: "gdrive", Root: "unimi:gdrive", Access: "read"},
		{Remote: "gdrive", Root: "unimi/../other", Access: "read"},
		{Remote: "gdrive", Root: "unimi//snapshots", Access: "read"},
		{Remote: "gdrive", Root: "//unimi", Access: "read"},
		{Remote: "gdrive", Root: "unimi//", Access: "read"},
		{Remote: "gdrive", Root: "unimi", Access: ""},
	} {
		if err := c.Validate(); err == nil {
			t.Fatalf("expected invalid config: %+v", c)
		}
	}
}

func TestSnapshotIndexPathAndRecord(t *testing.T) {
	got, err := SnapshotIndexPath("ws_demo", "S-0001")
	if err != nil || got != ".unimi/snapshot-index/v1/ws_demo/S-0001.json" {
		t.Fatalf("index path = %q, err = %v", got, err)
	}
	record := SnapshotIndexRecord{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "r1", DigestSHA256: strings.Repeat("a", 64), CreatedAt: time.Unix(10, 0).UTC()}
	data, err := EncodeSnapshotIndex(record)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeSnapshotIndex(data)
	if err != nil || decoded != record {
		t.Fatalf("record round trip = %+v, err = %v", decoded, err)
	}
	if _, err := DecodeSnapshotIndex([]byte(`{"workspace":"ws_demo","snapshot":"S-0001","revision":"r1","digest_sha256":"bad"}`)); err == nil {
		t.Fatal("invalid remote index was accepted")
	}
	if _, err := SnapshotIndexPath("ws/escape", "S-0001"); err == nil {
		t.Fatal("expected traversal key rejection")
	}
}

func TestSnapshotIndexPresence(t *testing.T) {
	record := SnapshotIndexRecord{Workspace: "ws_demo", Snapshot: "S-0001", Revision: "r1", DigestSHA256: strings.Repeat("a", 64), SizeBytes: 3, CreatedAt: time.Unix(10, 0).UTC()}
	observed := time.Unix(20, 0).UTC()
	got, err := SnapshotIndexPresence(record, "node_gdrive", "index://ws_demo/S-0001", observed, time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Presence.Provider != "restic" || !got.Verified || !got.FreshUntil.Equal(observed.Add(time.Hour)) {
		t.Fatalf("presence=%+v", got)
	}
	if _, err := SnapshotIndexPresence(record, "", "index://x", observed, time.Hour, true); err == nil {
		t.Fatal("empty node accepted")
	}
}

func TestRcloneIndexRunnerUsesEphemeralConfigAndValidatesIndex(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "rclone-fixture")
	const record = `{"workspace":"ws_demo","snapshot":"S-0001","revision":"r1","digest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size_bytes":3,"created_at":"1970-01-01T00:00:10Z"}`
	script := "#!/bin/sh\nif [ \"$3\" = cat ]; then printf '%s' '" + record + "'; exit 0; fi\nif [ \"$3\" = rcat ]; then cat >/dev/null; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	runner := RcloneIndexRunner{Binary: binary, TempDir: dir}
	config := []byte("[gdrive]\ntoken=fixture\n")
	c := GDriveConfig{Remote: "gdrive", Root: "unimi", Access: "append-only"}
	got, err := runner.ReadIndex(context.Background(), c, "ws_demo", "S-0001", config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSnapshotIndex(got); err != nil {
		t.Fatal(err)
	}
	if err := runner.WriteIndex(context.Background(), c, "ws_demo", "S-0001", config, got); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("ephemeral config or fixture residue remained: %v", entries)
	}
}

func TestRcloneIndexRunnerRejectsReadOnlyWriteAndOversizedIndex(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "rclone-fixture")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nhead -c 17000 /dev/zero\n"), 0700); err != nil {
		t.Fatal(err)
	}
	runner := RcloneIndexRunner{Binary: binary, TempDir: dir}
	config := []byte("[gdrive]\ntoken=fixture\n")
	readOnly := GDriveConfig{Remote: "gdrive", Root: "unimi", Access: "read"}
	if err := runner.WriteIndex(context.Background(), readOnly, "ws_demo", "S-0001", config, []byte("x")); err == nil {
		t.Fatal("read-only write was accepted")
	}
	appendOnly := GDriveConfig{Remote: "gdrive", Root: "unimi", Access: "append-only"}
	if _, err := runner.ReadIndex(context.Background(), appendOnly, "ws_demo", "S-0001", config); err == nil {
		t.Fatal("oversized index was accepted")
	}
}

func TestGDrivePresenceProviderObservesValidatedIndex(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "rclone-fixture")
	const record = `{"workspace":"ws_demo","snapshot":"S-0001","revision":"r1","digest_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size_bytes":3,"created_at":"1970-01-01T00:00:10Z"}`
	script := "#!/bin/sh\nif [ \"$3\" = cat ]; then printf '%s' '" + record + "'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	provider := GDrivePresenceProvider{
		Runner:   RcloneIndexRunner{Binary: binary, TempDir: dir},
		Config:   GDriveConfig{Remote: "gdrive", Root: "unimi", Access: "read"},
		Node:     "node_gdrive",
		FreshFor: time.Hour,
		ReadConfig: func(context.Context) ([]byte, error) {
			return []byte("[gdrive]\ntoken=fixture\n"), nil
		},
	}
	observations, err := provider.ObservePresence(context.Background(), snapshot.PresenceRequest{Workspace: "ws_demo", Snapshot: "S-0001"})
	if err != nil || len(observations) != 1 {
		t.Fatalf("observations=%+v err=%v", observations, err)
	}
	if observations[0].Presence.Revision != "r1" || observations[0].Presence.Node != "node_gdrive" || !observations[0].Verified {
		t.Fatalf("observation=%+v", observations[0])
	}
}
