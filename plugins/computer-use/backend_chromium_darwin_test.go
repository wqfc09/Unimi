//go:build darwin && cgo

package computeruse

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
)

func TestMacOSChromiumIsolatedForm(t *testing.T) {
	if os.Getenv("UNIMI_CHROMIUM_LIVE_TEST") != "1" {
		t.Skip("live isolated Chromium fixture is opt-in")
	}
	const appID = "org.chromium.Chromium"
	const browser = "/Applications/Chromium.app/Contents/MacOS/Chromium"
	if _, err := os.Stat(browser); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := (darwinBackend{}).ready(); err != nil {
		t.Fatal(err)
	}
	app, err := openDarwinApplication(appID)
	if err == nil {
		app.close()
		t.Fatal("验收需要 Chromium bundle 尚未运行")
	}
	if errs.Normalize(err).Reason != "desktop_app_not_running" {
		t.Fatalf("无法确认 Chromium bundle 没有运行：%v", err)
	}
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture.html")
	if err := os.WriteFile(fixture, []byte(chromiumDesktopForm), 0600); err != nil {
		t.Fatal(err)
	}
	page := (&url.URL{Scheme: "file", Path: fixture}).String()
	profile := filepath.Join(root, "profile")
	browserProcess := exec.CommandContext(ctx, browser,
		"--user-data-dir="+profile, "--force-renderer-accessibility", "--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-component-update", "--disable-sync", "--disable-extensions",
		"--disable-breakpad", "--disable-crash-reporter", "--password-store=basic", "--app="+page)
	browserProcess.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := browserProcess.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-browserProcess.Process.Pid, syscall.SIGTERM)
		_ = browserProcess.Wait()
	}()
	m, err := New(Config{AllowedApps: []string{appID}, Authorize: func(context.Context) error {
		app, err := openDarwinApplication(appID)
		if err != nil {
			return err
		}
		defer app.close()
		if int(app.pid) != browserProcess.Process.Pid {
			return errs.New(errs.PermissionDenied, "fixture_app_pid_mismatch", "桌面应用进程不属于本次验收")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}

	awaitValue := func(identifier, want string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			value, err := m.inspect(ctx, InspectInput{AppID: appID, Identifier: identifier}, nil)
			if err == nil {
				output := value.(InspectOutput)
				if len(output.Controls) == 1 && output.Controls[0].Value != nil && *output.Controls[0].Value == want {
					t.Logf("desktop.inspect %s (%s) = %q", identifier, output.Controls[0].Role, want)
					return
				}
			}
			if time.Now().After(deadline) {
				all, inspectErr := m.inspect(ctx, InspectInput{AppID: appID}, nil)
				t.Fatalf("%s 未观察到 %q：%+v %v，树：%+v %v", identifier, want, value, err, all, inspectErr)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	awaitValue("dom:fixture-result", "ready")
	value, err := m.inspect(ctx, InspectInput{AppID: appID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	controls := value.(InspectOutput).Controls
	for _, wanted := range []struct{ id, role string }{
		{"dom:fixture-input", "AXTextField"}, {"dom:fixture-apply", "AXButton"},
	} {
		if !slices.ContainsFunc(controls, func(control Control) bool {
			return control.Identifier == wanted.id && control.Role == wanted.role
		}) {
			t.Fatalf("未发现 %s (%s)", wanted.id, wanted.role)
		}
		t.Logf("desktop.inspect 发现 %s (%s)", wanted.id, wanted.role)
	}
	if value, err := m.inspect(ctx, InspectInput{AppID: appID, Identifier: "dom:fixture-secret"}, nil); err != nil || len(value.(InspectOutput).Controls) != 0 {
		t.Fatalf("密码字段进入输出：%v %v", value, err)
	}
	if _, err := m.typeText(ctx, TypeInput{AppID: appID, Identifier: "dom:fixture-secret", Text: "should not be written"}, nil); err == nil || errs.Normalize(err).Reason != "desktop_control_not_editable" {
		t.Fatalf("密码字段接受了文本替换：%v", err)
	}
	if _, err := m.click(ctx, ClickInput{AppID: appID, Identifier: "fixture-apply"}, nil); err == nil || errs.Normalize(err).Reason != "desktop_control_not_found" {
		t.Fatalf("未限定来源的标识匹配了网页按钮：%v", err)
	}
	t.Log("密码控件未被暴露或写入，裸原生 ID 未匹配网页控件")
	const sample = "你好 Chromium"
	for _, action := range []func() (any, error){
		func() (any, error) {
			return m.typeText(ctx, TypeInput{AppID: appID, Identifier: "dom:fixture-input", Text: sample}, nil)
		},
		func() (any, error) {
			return m.click(ctx, ClickInput{AppID: appID, Identifier: "dom:fixture-apply"}, nil)
		},
	} {
		value, err := action()
		if err != nil || !value.(ActionOutput).Applied {
			t.Fatalf("桌面动作未确认：%+v %v", value, err)
		}
		t.Logf("AX action applied: %s", value.(ActionOutput).Identifier)
	}
	awaitValue("dom:fixture-result", "Applied: "+sample)
}

const chromiumDesktopForm = `<!doctype html>
<html lang="en"><meta charset="utf-8"><title>Unimi isolated accessibility fixture</title>
<label for="fixture-input">Message</label>
<input id="fixture-input" type="text">
<label for="fixture-secret">Protected</label>
<input id="fixture-secret" type="password" value="synthetic browser fixture only">
<button type="button" id="fixture-apply">Apply</button>
<label for="fixture-result">Result</label>
<input id="fixture-result" type="text" readonly value="ready">
<script>
const input = document.getElementById('fixture-input');
const result = document.getElementById('fixture-result');
document.getElementById('fixture-apply').addEventListener('click', () => {
  result.value = 'Applied: ' + input.value;
});
</script></html>`
