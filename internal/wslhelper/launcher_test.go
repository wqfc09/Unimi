package wslhelper

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf16"
)

func windowsText(s string, bom bool) []byte {
	var encoded []byte
	if bom {
		encoded = append(encoded, 0xFF, 0xFE)
	}
	for _, word := range utf16.Encode([]rune(s)) {
		encoded = binary.LittleEndian.AppendUint16(encoded, word)
	}
	return encoded
}

func TestListDecodesAndPreservesDistributionNames(t *testing.T) {
	ctx := context.Background()
	run := func(_ context.Context, _ io.Reader, stdout, _ io.Writer, args ...string) error {
		switch strings.Join(args, " ") {
		case "--list --quiet":
			_, _ = stdout.Write(windowsText("Ubuntu Dev\r\n测试发行版\r\n", true))
		case "--list --running --quiet":
			_, _ = stdout.Write(windowsText("测试发行版\r\n", false))
		default:
			t.Fatalf("unexpected WSL arguments %v", args)
		}
		return nil
	}
	got, err := List(ctx, run)
	want := []Distribution{{Name: "Ubuntu Dev"}, {Name: "测试发行版", Running: true}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v, err %v", got, want, err)
	}
	if decoded := decodeWindowsOutput([]byte("Debian\r\n")); decoded != "Debian\r\n" {
		t.Fatal("UTF-8 output did not round-trip")
	}
}

func TestImportAndServePreserveBytesAndArgumentBoundaries(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	source := fstest.MapFS{
		"资料 文件/图.bin": &fstest.MapFile{Data: []byte{0, 255, 0xA1, 0x1A, 0, 13, 10}, Mode: 0600},
		"空 目录":        &fstest.MapFile{Mode: fs.ModeDir | 0700},
	}
	target := Target{Distribution: "ubuntu dev", Home: "/home/demo/space home", Unimi: "/opt/unimi bundle/unimi"}
	command := []string{"--distribution", "Ubuntu Dev", "--cd", "/", "--exec", target.Unimi, "--home", target.Home, "wsl"}
	var imported ImportReceipt
	var launched bool
	run := func(ctx context.Context, stdin io.Reader, stdout, _ io.Writer, args ...string) error {
		if slices.Equal(args, []string{"--list", "--quiet"}) {
			_, _ = io.WriteString(stdout, "Ubuntu Dev\n")
			return nil
		}
		if slices.Equal(args, append(slices.Clone(command), "receive")) {
			var err error
			imported, err = receiveInStore(ctx, parent, stdin)
			if err != nil {
				return err
			}
			imported.Workspace = target.Home + "/" + importsName + "/" + imported.ID + "/workspace"
			return json.NewEncoder(stdout).Encode(imported)
		}
		if slices.Equal(args, append(slices.Clone(command), "serve", "--import", imported.ID)) && stdin == nil {
			launched = true
			return nil
		}
		return errors.New("unexpected WSL command")
	}
	receipt, err := Import(ctx, run, target, source, io.Discard)
	if err != nil || receipt != imported || !validImportID(receipt.ID) {
		t.Fatalf("receipt %+v, err %v", receipt, err)
	}
	root := filepath.Join(parent, receipt.ID, "workspace")
	if actual, err := os.ReadFile(filepath.Join(root, "资料 文件", "图.bin")); err != nil || !bytes.Equal(actual, source["资料 文件/图.bin"].Data) {
		t.Fatalf("binary data changed: %v %v", actual, err)
	}
	if info, err := os.Stat(filepath.Join(root, "空 目录")); err != nil || !info.IsDir() {
		t.Fatalf("empty directory missing: %v %v", info, err)
	}
	if err := Serve(ctx, run, target, receipt.ID, io.Discard, io.Discard); err != nil || !launched {
		t.Fatalf("bounded launch failed: %v", err)
	}
	file := filepath.Join(root, "资料 文件", "图.bin")
	if err := os.WriteFile(file, []byte("local edit"), 0600); err != nil {
		t.Fatal(err)
	}
	second, err := Import(ctx, run, target, source, io.Discard)
	if err != nil || second.ID == receipt.ID {
		t.Fatalf("second import reused the first workspace: %+v %v", second, err)
	}
	if edited, err := os.ReadFile(file); err != nil || string(edited) != "local edit" {
		t.Fatalf("second import changed existing workspace data: %q %v", edited, err)
	}
}

func TestImportRejectsTruncatedCorruptedAndSymlinkStreams(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	var valid bytes.Buffer
	files := fstest.MapFS{"file": &fstest.MapFile{Data: []byte("expected")}}
	if err := writeWire(ctx, &valid, files); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(valid.Bytes())
	corrupt[len(corrupt)-1] ^= 1
	for _, data := range [][]byte{valid.Bytes()[:valid.Len()-footerSize], corrupt} {
		if result, err := receiveInStore(ctx, parent, bytes.NewReader(data)); err == nil || result.ID != "" {
			t.Fatalf("invalid stream was published: %+v, %v", result, err)
		}
	}
	files["external-link"] = &fstest.MapFile{Data: []byte("outside"), Mode: fs.ModeSymlink}
	var failed bytes.Buffer
	if err := writeWire(ctx, &failed, files); err == nil {
		t.Fatal("symbolic link was exported")
	}
	if receipt, err := receiveInStore(ctx, parent, &failed); err == nil || receipt.ID != "" {
		t.Fatalf("producer failure was published: %+v %v", receipt, err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("failed import left published/staging data: %v %v", entries, err)
	}
}

func TestImportLargeFileAndFailedRead(t *testing.T) {
	dir := t.TempDir()
	const size = 64<<20 + 123
	f, err := os.Create(filepath.Join(dir, "large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("end"), size-3); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	target := Target{Distribution: "Ubuntu", Home: "/home/me/.unimi", Unimi: DefaultUnimiPath}
	run := func(ctx context.Context, in io.Reader, out, _ io.Writer, args ...string) error {
		if args[0] == "--list" {
			_, err := io.WriteString(out, "Ubuntu\n")
			return err
		}
		r, err := receiveInStore(ctx, parent, in)
		if err != nil {
			return err
		}
		r.Workspace = target.Home + "/" + importsName + "/" + r.ID + "/workspace"
		body, err := json.Marshal(r)
		if err != nil {
			return err
		}
		_, err = out.Write(windowsText(string(body), true))
		return err
	}
	r, err := Import(t.Context(), run, target, os.DirFS(dir), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.Open(filepath.Join(parent, r.ID, "workspace", "large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	var tail [4]byte
	if n, err := body.ReadAt(tail[:], size-3); n != 3 || err != io.EOF || string(tail[:n]) != "end" {
		t.Fatalf("large file tail: %q, %v", tail, err)
	}
	if _, err := Import(t.Context(), run, target, deniedSource{os.DirFS(dir)}, io.Discard); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("source access error lost: %v", err)
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 || entries[0].Name() != r.ID {
		t.Fatalf("incomplete import published: %v, %v", entries, err)
	}
}

type deniedSource struct{ fs.FS }

func (s deniedSource) Open(name string) (fs.File, error) {
	if name == "large.bin" {
		return nil, fs.ErrPermission
	}
	return s.FS.Open(name)
}
