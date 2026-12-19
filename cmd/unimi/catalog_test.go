package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/internal/app"
)

func TestCatalogCLIAndInvokeUseSameResultsAndValidation(t *testing.T) {
	home := startCLIService(t, true)
	for _, test := range []struct {
		generated []string
		raw       string
		code      errs.Code
	}{{[]string{"fs", "read", "--path", "note.txt"}, `{"path":"note.txt"}`, ""}, {[]string{"fs", "read"}, `{}`, errs.InvalidInput}} {
		generated, generatedErr := runCLI(t, append([]string{"--home", home, "--json"}, test.generated...)...)
		invoked, invokeErr := runCLI(t, "--home", home, "--json", "invoke", "fs.read", test.raw)
		if (generatedErr == nil) != (test.code == "") || (invokeErr == nil) != (test.code == "") {
			t.Fatalf("generated=%s %v; invoke=%s %v", generated, generatedErr, invoked, invokeErr)
		}
		var generatedResult, invokedResult op.Result
		if err := json.Unmarshal([]byte(generated), &generatedResult); err != nil {
			t.Fatalf("CLI JSON: %s: %v", generated, err)
		}
		if err := json.Unmarshal([]byte(invoked), &invokedResult); err != nil {
			t.Fatal(err)
		}
		if generatedResult.Op == "" || invokedResult.Op == "" || !reflect.DeepEqual(generatedResult.Data, invokedResult.Data) {
			t.Fatalf("different results: generated=%+v invoked=%+v", generatedResult, invokedResult)
		}
		if test.code != "" && (generatedResult.Err.Code != invokedResult.Err.Code || generatedResult.Err.Reason != invokedResult.Err.Reason) {
			t.Fatalf("different validation: generated=%+v invoked=%+v", generatedResult, invokedResult)
		}
	}
	help, err := runCLI(t, "--home", home, "fs", "read", "--help")
	if err != nil || !strings.Contains(help, "--path") || !strings.Contains(help, "必填") {
		t.Fatalf("schema help=%s err=%v", help, err)
	}
	output, err := runCLI(t, "--home", home, "-v", "fs", "read")
	if err == nil || !strings.Contains(err.Error(), "reason: required_field") || !strings.Contains(err.Error(), "op_") || !json.Valid([]byte(output)) {
		t.Fatalf("verbose error: stdout=%s err=%v", output, err)
	}
	failure := errs.New(errs.Conflict, "conflict", "请重读文件")
	failure.NextActions = []op.Suggestion{{Op: "fs.read", Args: map[string]any{"path": "note.txt"}, Why: "取得最新版本"}}
	if strings.Contains(operationError(failure, false).Error(), "next_actions") || !strings.Contains(operationError(failure, true).Error(), "next_actions: fs.read") {
		t.Fatal("next_actions projection does not follow verbose flag")
	}
}

func TestCLIHelpWorksOfflineAndHidesUnloadedOperations(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"fs", "read", "--help"}} {
		output, err := runCLI(t, args...)
		if err != nil || output == "" {
			t.Fatalf("offline help: %s %v", output, err)
		}
	}
	home := startCLIService(t, false)
	output, err := runCLI(t, "--home", home, "fs", "--help")
	if err != nil || strings.Contains(output, "--path") || strings.Contains(output, "read ") {
		t.Fatalf("unloaded plugin appears available: %s %v", output, err)
	}
	if _, err := runCLI(t, "--home", home, "fs", "read", "--path", "note.txt"); err == nil {
		t.Fatal("unloaded file operation accepted")
	}
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	command := command()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(args)
	err := command.ExecuteContext(context.Background())
	return output.String(), err
}

func startCLIService(t *testing.T, files bool) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "unimi-cli-")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	workspace := ""
	if files {
		workspace = filepath.Join(root, "workspace")
		if err := os.Mkdir(workspace, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "note.txt"), []byte("hello CLI\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- app.Serve(ctx, home, "node_cli", workspace, false) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-ended:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("CLI service did not stop")
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := app.Call(context.Background(), home, op.Request{Name: "tools.search"})
		if err == nil && result.Err == nil {
			return home
		}
		if time.Now().After(deadline) {
			t.Fatalf("CLI service not ready: %+v %v", result, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
