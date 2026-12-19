//go:build darwin && cgo

package computeruse

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMacOSDesktopFixture(t *testing.T) {
	if os.Getenv("UNIMI_DESKTOP_LIVE_TEST") != "1" {
		t.Skip("live AppKit fixture is opt-in")
	}
	const appID = "dev.unimi.generated-desktop-fixture"
	m, err := New(Config{AllowedApps: []string{appID}, Authorize: func(context.Context) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.native.ready(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	contents := filepath.Join(t.TempDir(), "Unimi Fixture.app", "Contents")
	if err := os.MkdirAll(filepath.Join(contents, "MacOS"), 0700); err != nil {
		t.Fatal(err)
	}
	const plist = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>` + appID + `</string>
<key>CFBundleExecutable</key><string>DesktopFixture</string>
<key>CFBundlePackageType</key><string>APPL</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(contents, "MacOS", "DesktopFixture")
	if out, err := exec.CommandContext(ctx, "xcrun", "swiftc", "testdata/DesktopFixture.swift", "-o", binary).CombinedOutput(); err != nil {
		t.Fatalf("compile desktop fixture: %v\n%s", err, out)
	}
	app := exec.CommandContext(ctx, binary)
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = app.Process.Kill()
		_ = app.Wait()
	}()
	awaitValue := func(identifier, wanted string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			value, err := m.inspect(ctx, InspectInput{AppID: appID, Identifier: identifier}, nil)
			if err == nil {
				out := value.(InspectOutput)
				if len(out.Controls) == 1 && out.Controls[0].Value != nil && *out.Controls[0].Value == wanted {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not show %q: %+v %v", identifier, wanted, value, err)
			}
			time.Sleep(75 * time.Millisecond)
		}
	}
	awaitValue("result", "ready")
	if value, err := m.inspect(ctx, InspectInput{AppID: appID, Identifier: "protected"}, nil); err != nil || len(value.(InspectOutput).Controls) != 0 {
		t.Fatalf("secure field was not excluded: %v %v", value, err)
	}
	if _, err := m.typeText(ctx, TypeInput{AppID: appID, Identifier: "message", Text: "你好 Unimi"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.click(ctx, ClickInput{AppID: appID, Identifier: "apply"}, nil); err != nil {
		t.Fatal(err)
	}
	awaitValue("result", "Applied: 你好 Unimi")
}
