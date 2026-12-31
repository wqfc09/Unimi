package unimissh

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSFTPDirectoryPages(t *testing.T) {
	root := t.TempDir()
	for i := range 301 {
		name := fmt.Sprintf("文件%d", i)
		if i < 100 {
			name = stagingPrefix + name
		}
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, ctx, stop := loopback(t, ServerConfig{Root: root, SFTPRead: true})
	defer stop()
	client, err := cfg.OpenSFTP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for range 2 {
		items, err := client.ReadDir(".")
		if err != nil || len(items) != 201 {
			t.Fatal(len(items), err)
		}
		seen := map[string]bool{}
		for _, item := range items {
			if seen[item.Name()] || item.Name()[0] == '.' {
				t.Fatal(item.Name())
			}
			seen[item.Name()] = true
		}
	}
}
