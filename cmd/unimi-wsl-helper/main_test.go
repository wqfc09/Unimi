package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"slices"
	"testing"
	"unicode/utf16"
)

func TestStatusPreservesEnvelopeAndRejectsUnscopedInput(t *testing.T) {
	const envelope = "{\"op\":\"op_example\",\"data\":{\"node\":\"node_local\",\"label\":\"测试机\"}}\n"
	for _, invalid := range [][]string{{"--user", "root"}, {"--user", "--exec"}, {"--home", "/home/../root"}, {"other.operation"}, {"--distro", "NotInstalled"}} {
		cmd := command(func(_ context.Context, _ io.Reader, out, _ io.Writer, args ...string) error {
			if !slices.Equal(args, []string{"--list", "--quiet"}) {
				t.Fatalf("unexpected invocation %v", args)
			}
			_, err := io.WriteString(out, "Ubuntu Dev\n")
			return err
		})
		cmd.SetArgs(append([]string{"status", "--home", "/home/demo", "--distro", "Ubuntu Dev"}, invalid...))
		if err := cmd.Execute(); err == nil {
			t.Fatalf("accepted %v", invalid)
		}
	}
	cmd := command(func(_ context.Context, in io.Reader, out, _ io.Writer, args ...string) error {
		text := "Ubuntu Dev\r\r\n\x00"
		if !slices.Equal(args, []string{"--list", "--quiet"}) {
			want := []string{"--distribution", "Ubuntu Dev", "--user", "demo", "--cd", "/", "--exec", "/opt/应用/unimi", "--home", "/home/demo/私有 目录", "--json", "wsl", "status"}
			if in != nil || !slices.Equal(args, want) {
				t.Fatalf("unexpected status invocation %v", args)
			}
			text = envelope
		}
		return binary.Write(out, binary.LittleEndian, utf16.Encode([]rune(text)))
	})
	cmd.SetArgs([]string{"status", "--json", "--home", "/home/demo/私有 目录", "--user", "demo", "--distro", "ubuntu dev", "--unimi", "/opt/应用/unimi"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil || out.String() != envelope {
		t.Fatalf("status output %q: %v", out.String(), err)
	}
}
