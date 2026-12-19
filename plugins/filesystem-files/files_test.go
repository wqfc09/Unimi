package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

func testModule(t *testing.T) (*Module, string) {
	t.Helper()
	root := t.TempDir()
	module, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = module.Close(context.Background()) })
	return module, root
}

func requireCode(t *testing.T, err error, code errs.Code) *errs.Error {
	t.Helper()
	var standard *errs.Error
	if !errors.As(err, &standard) {
		t.Fatalf("expected standard error %q, got %T: %v", code, err, err)
	}
	if standard.Code != code {
		t.Fatalf("expected code %q, got %q (%v)", code, standard.Code, err)
	}
	return standard
}

func TestReadLineWindow(t *testing.T) {
	ctx := context.Background()
	module, root := testModule(t)
	if err := os.WriteFile(filepath.Join(root, "lines.txt"), []byte("zero\none\ntwo\nthree"), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := module.handleRead(ctx, ReadInput{Path: "lines.txt", Encoding: "utf-8", LineOffset: 1, LineLimit: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := read.(ReadOutput).Content; got != "one\ntwo" {
		t.Fatalf("line window = %q", got)
	}
	if _, err := module.handleRead(ctx, ReadInput{Path: "lines.txt", Encoding: "gbk"}, nil); err == nil {
		t.Fatal("unsupported encoding unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.InvalidInput)
	}
}

func TestReadWriteRevisionCAS(t *testing.T) {
	ctx := context.Background()
	module, root := testModule(t)
	filePath := filepath.Join(root, "note.txt")
	if err := os.WriteFile(filePath, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	initial, err := module.Stat(ctx, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	written, err := module.Write(ctx, "note.txt", strings.NewReader("after with a different size"), initial.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if written.Revision == initial.Revision {
		t.Fatalf("revision did not change after write: %q", written.Revision)
	}
	if _, err := module.Write(ctx, "note.txt", strings.NewReader("stale"), initial.Revision); err == nil {
		t.Fatal("stale revision unexpectedly wrote the file")
	} else {
		requireCode(t, err, errs.Conflict)
	}
	content, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "after with a different size" {
		t.Fatalf("stale write changed file: %q", content)
	}

	created, err := module.Write(ctx, "new.txt", strings.NewReader("new"), "")
	if err != nil {
		t.Fatal(err)
	}
	if created.Revision == "" {
		t.Fatal("new file was not assigned a revision")
	}
	if _, err := module.Write(ctx, "new.txt", strings.NewReader("overwrite"), ""); err == nil {
		t.Fatal("empty revision unexpectedly overwrote an existing file")
	} else {
		requireCode(t, err, errs.Conflict)
	}

	read, err := module.handleRead(ctx, ReadInput{Path: "note.txt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := read.(ReadOutput).Content; got != "after with a different size" {
		t.Fatalf("read content = %q", got)
	}
	if _, err := module.Write(ctx, "bad.txt", strings.NewReader(string([]byte{0xff})), ""); err == nil {
		t.Fatal("invalid UTF-8 write unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.InvalidInput)
		if standard, _ := err.(*errs.Error); standard.Reason != "invalid_utf8" {
			t.Fatalf("invalid UTF-8 reason = %q", standard.Reason)
		}
	}

	large := strings.Repeat("x", maxInlineReadBytes+1)
	if err := os.WriteFile(filepath.Join(root, "large.txt"), []byte(large), 0o600); err != nil {
		t.Fatal(err)
	}
	end := int64(20)
	partial, err := module.handleRead(ctx, ReadInput{Path: "large.txt", Range: &ReadRange{Start: 10, End: &end}}, nil)
	if err != nil {
		t.Fatalf("short range from large file: %v", err)
	}
	if got := partial.(ReadOutput).Content; got != strings.Repeat("x", 10) {
		t.Fatalf("short range content = %q", got)
	}
	if _, err := module.handleRead(ctx, ReadInput{Path: "large.txt"}, nil); err == nil {
		t.Fatal("oversized inline read unexpectedly succeeded")
	} else if standard := requireCode(t, err, errs.InvalidInput); standard.Reason != "too_large" {
		t.Fatalf("oversized read reason = %q", standard.Reason)
	}
	if err := os.WriteFile(filepath.Join(root, "utf8.txt"), []byte("a你b"), 0o600); err != nil {
		t.Fatal(err)
	}
	partialRuneEnd := int64(3)
	if _, err := module.handleRead(ctx, ReadInput{Path: "utf8.txt", Range: &ReadRange{Start: 2, End: &partialRuneEnd}}, nil); err == nil {
		t.Fatal("range splitting a UTF-8 rune unexpectedly succeeded")
	} else if standard := requireCode(t, err, errs.InvalidInput); standard.Reason != "invalid_utf8" {
		t.Fatalf("split UTF-8 range reason = %q", standard.Reason)
	}
}

func TestReadBatchIsStableAndBudgeted(t *testing.T) {
	ctx := context.Background()
	module, root := testModule(t)
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("b\nline"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := module.handleReadBatch(ctx, ReadBatchInput{Files: []ReadBatchFile{{Path: "b.txt"}, {Path: "a.txt"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	output := result.(ReadBatchOutput)
	if len(output.Items) != 2 || output.Items[0].Path != "a.txt" || output.Items[1].Path != "b.txt" || output.Items[1].LineEnd != 2 || output.BudgetUsed != 7 {
		t.Fatalf("unexpected batch result: %+v", output)
	}
	if _, err := module.handleReadBatch(ctx, ReadBatchInput{Files: []ReadBatchFile{{Path: "a.txt"}, {Path: "b.txt"}}, TotalMaxBytes: 2}, nil); err == nil {
		t.Fatal("over-budget batch unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.InvalidInput)
	}
}

func TestRootBoundaryAndSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	module, root := testModule(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := module.Stat(cancelled, "."); err == nil {
		t.Fatal("cancelled context unexpectedly continued")
	} else {
		requireCode(t, err, errs.Cancelled)
	}
	inside := filepath.Join(root, "inside.txt")
	if err := os.WriteFile(inside, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := module.Stat(ctx, inside); err != nil {
		t.Fatalf("absolute path inside root: %v", err)
	}
	if _, err := module.Stat(ctx, filepath.Dir(root)); err == nil {
		t.Fatal("absolute path outside root unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.PermissionDenied)
	}
	if _, err := module.Stat(ctx, "../outside.txt"); err == nil {
		t.Fatal("relative traversal unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.InvalidInput)
	}

	external := filepath.Join(t.TempDir(), "external.txt")
	if err := os.WriteFile(external, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	reader, _, err := module.Open(ctx, "escape.txt")
	if reader != nil {
		_ = reader.Close()
	}
	if err == nil {
		t.Fatal("outside symlink unexpectedly opened")
	}
	requireCode(t, err, errs.PermissionDenied)
	data, err := os.ReadFile(external)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "outside" {
		t.Fatalf("outside fixture changed: %q", data)
	}
}

func TestSearchListAndMissingPath(t *testing.T) {
	ctx := context.Background()
	module, root := testModule(t)
	if err := os.MkdirAll(filepath.Join(root, "docs", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "one.txt"), []byte("needle one\nplain\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "sub", "two.txt"), []byte("other\nneedle two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	items, err := module.List(ctx, "docs", source.ListOpt{Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("recursive list returned %d entries: %+v", len(items), items)
	}
	result, err := module.handleSearch(ctx, SearchInput{Path: "docs", Query: "needle", Glob: "sub/*.txt"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hits := result.(SearchOutput).Matches
	if len(hits) != 1 || hits[0].Path != "docs/sub/two.txt" || hits[0].Line != 2 || hits[0].Text != "needle two" {
		t.Fatalf("unexpected search matches: %+v", hits)
	}
	if _, err := module.Stat(ctx, "missing.txt"); err == nil {
		t.Fatal("missing path unexpectedly succeeded")
	} else {
		requireCode(t, err, errs.NotFound)
	}
	if _, _, err := module.Open(ctx, "docs"); err == nil {
		t.Fatal("directory unexpectedly opened as text")
	} else {
		requireCode(t, err, errs.InvalidInput)
	}
	if _, err := module.handleSearch(ctx, SearchInput{Path: "docs", Query: "needle"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "bad.txt"), []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := module.handleRead(ctx, ReadInput{Path: "docs/bad.txt"}, nil); err == nil {
		t.Fatal("read silently accepted non-UTF-8 text")
	} else if standard := requireCode(t, err, errs.InvalidInput); standard.Reason != "invalid_utf8" {
		t.Fatalf("invalid read text reason = %q", standard.Reason)
	}
	if _, err := module.handleSearch(ctx, SearchInput{Path: "docs", Query: "needle"}, nil); err == nil {
		t.Fatal("search silently accepted non-UTF-8 text")
	} else {
		requireCode(t, err, errs.InvalidInput)
		if standard, _ := err.(*errs.Error); standard.Reason != "invalid_utf8" {
			t.Fatalf("invalid search text reason = %q", standard.Reason)
		}
	}
}
