package files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/roles/source"
)

func TestWorkspaceEdit(t *testing.T) {
	m, root := testModule(t)
	ctx := context.Background()
	info, err := m.Write(ctx, "test", strings.NewReader("aaa 旧"), "")
	if err != nil {
		t.Fatal(err)
	}
	in := EditInput{Workspace: "ws", Path: "test", Revision: info.Revision, New: "新内容"}
	for _, old := range []string{"", "aa", "不存在"} {
		in.Old = old
		_, err := m.handleEdit(ctx, in, nil)
		if requireCode(t, err, errs.Conflict).Reason != "cloud_edit_ambiguous" {
			t.Fatal(err)
		}
	}
	in.Old = "旧"
	result, err := m.handleEdit(ctx, in, nil)
	if err != nil || result.(source.Info).Revision == info.Revision {
		t.Fatalf("edit = %+v, %v", result, err)
	}
	_, err = m.handleEdit(ctx, in, nil)
	if requireCode(t, err, errs.Conflict).Reason != "revision_mismatch" {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "test"))
	if err != nil || string(data) != "aaa 新内容" {
		t.Fatalf("content = %q, %v", data, err)
	}
}

func TestWorkspaceExcerpt(t *testing.T) {
	m, root := testModule(t)
	ctx := context.Background()
	long := strings.Repeat("x", maxExcerptBytes-1) + "中文" + "needle" + strings.Repeat("末", 1<<19) + "行尾"
	if err := os.WriteFile(filepath.Join(root, "test"), []byte(long+"\n\nneedle a\nother\nneedle b"), 0600); err != nil {
		t.Fatal(err)
	}
	read := func(offset int64, query string) ExcerptOutput {
		t.Helper()
		v, err := m.handleExcerpt(ctx, ExcerptInput{Workspace: "ws", Path: "test", Offset: offset, Limit: 1, Query: query}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.(ExcerptOutput)
	}
	first := read(0, "")
	if !first.Truncated || !first.LineTruncated || first.NextOffset != 1 || first.Content != strings.Repeat("x", maxExcerptBytes-1) {
		t.Fatal("invalid UTF-8 boundary or missing truncation")
	}
	for _, query := range []string{"中文needle", "行尾"} {
		got := read(0, query)
		if !got.LineTruncated || !got.Truncated || got.NextOffset != 1 || !strings.HasPrefix(got.Content, "1: ") || !strings.Contains(got.Content, query) || len(got.Content) > maxExcerptBytes {
			t.Fatalf("invalid excerpt for %q", query)
		}
	}
	page := read(1, "needle")
	if page.Content != "3: needle a" || page.NextOffset != 4 || !page.Truncated || page.LineTruncated {
		t.Fatalf("%+v", page)
	}
	last := read(page.NextOffset, "needle")
	if last.Content != "5: needle b" || last.NextOffset != 5 || last.Truncated || last.Revision != first.Revision {
		t.Fatalf("%+v", last)
	}
	if got := read(5, ""); got.Content != "" || got.Truncated || got.NextOffset != 5 {
		t.Fatalf("%+v", got)
	}
}
