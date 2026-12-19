//go:build linux

package computeruse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/wqfc09/unimi/core/contract/errs"
)

type fakeProcessIdentity struct {
	pid uint32
	uid uint32
}

type fakeLinuxSession struct {
	apps       []accessibleRef
	identities map[string]fakeProcessIdentity
	childRefs  map[string][]accessibleRef
	names      map[string]string
	roles      map[string]string
	values     map[string]string
	clicked    []string
	typed      map[string]string
	closed     bool
}

func (s *fakeLinuxSession) applications(context.Context) ([]accessibleRef, error) {
	return s.apps, nil
}

func (s *fakeLinuxSession) processIdentity(_ context.Context, busName string) (uint32, uint32, error) {
	identity, ok := s.identities[busName]
	if !ok {
		return 0, 0, errors.New("unknown accessibility bus owner")
	}
	return identity.pid, identity.uid, nil
}

func (s *fakeLinuxSession) name(_ context.Context, ref accessibleRef) (string, error) {
	return s.names[linuxRefKey(ref)], nil
}

func (s *fakeLinuxSession) role(_ context.Context, ref accessibleRef) (string, error) {
	return s.roles[linuxRefKey(ref)], nil
}

func (s *fakeLinuxSession) children(_ context.Context, ref accessibleRef) ([]accessibleRef, error) {
	return s.childRefs[linuxRefKey(ref)], nil
}

func (s *fakeLinuxSession) text(_ context.Context, ref accessibleRef) (string, error) {
	return s.values[linuxRefKey(ref)], nil
}

func (s *fakeLinuxSession) click(_ context.Context, ref accessibleRef) error {
	s.clicked = append(s.clicked, linuxRefKey(ref))
	return nil
}

func (s *fakeLinuxSession) typeText(_ context.Context, ref accessibleRef, text string) error {
	s.typed[linuxRefKey(ref)] = text
	s.values[linuxRefKey(ref)] = text
	return nil
}

func (s *fakeLinuxSession) close() error {
	s.closed = true
	return nil
}

func linuxRefKey(ref accessibleRef) string { return ref.BusName + string(ref.Path) }

func fixtureLinuxBackend(session *fakeLinuxSession, uid int, exes map[uint32]string) linuxBackend {
	return linuxBackend{
		openSession: func(context.Context) (linuxATSPISession, error) { return session, nil },
		currentUID:  func() int { return uid },
		executable: func(pid uint32) (string, error) {
			executable, ok := exes[pid]
			if !ok {
				return "", fmt.Errorf("unknown pid %d", pid)
			}
			return executable, nil
		},
	}
}

func TestLinuxBackendUsesUIDAndExecutablePathForAppAllowlist(t *testing.T) {
	uid := uint32(os.Getuid())
	root := accessibleRef{BusName: ":1.42", Path: linuxAccessibleRoot}
	button := accessibleRef{BusName: root.BusName, Path: dbus.ObjectPath(linuxAccessibleRoot + "/button")}
	entry := accessibleRef{BusName: root.BusName, Path: dbus.ObjectPath(linuxAccessibleRoot + "/entry")}
	foreign := accessibleRef{BusName: ":1.43", Path: linuxAccessibleRoot}
	other := accessibleRef{BusName: ":1.44", Path: linuxAccessibleRoot}
	session := &fakeLinuxSession{
		apps:       []accessibleRef{foreign, other, root},
		identities: map[string]fakeProcessIdentity{":1.42": {pid: 42, uid: uid}, ":1.43": {pid: 43, uid: uid + 1}, ":1.44": {pid: 44, uid: uid}},
		childRefs: map[string][]accessibleRef{
			linuxRefKey(root): {button, entry},
		},
		names:  map[string]string{linuxRefKey(button): "Run", linuxRefKey(entry): "Message"},
		roles:  map[string]string{linuxRefKey(button): "push button", linuxRefKey(entry): "entry"},
		values: map[string]string{linuxRefKey(entry): "before"},
		typed:  make(map[string]string),
	}
	backend := fixtureLinuxBackend(session, int(uid), map[uint32]string{
		42: "/usr/bin/allowed-app", 43: "/usr/bin/allowed-app", 44: "/usr/bin/other-app",
	})

	if err := backend.ready(); err != nil {
		t.Fatal(err)
	}
	inspected, err := backend.inspect(InspectInput{AppID: "/usr/bin/allowed-app"})
	if err != nil {
		t.Fatal(err)
	}
	if inspected.AppID != "/usr/bin/allowed-app" || len(inspected.Controls) != 2 || inspected.Controls[1].Value == nil || *inspected.Controls[1].Value != "before" {
		t.Fatalf("unexpected accessibility projection: %+v", inspected)
	}
	buttonID := inspected.Controls[0].Identifier
	entryID := inspected.Controls[1].Identifier
	if err := backend.click(ClickInput{AppID: inspected.AppID, Identifier: buttonID}); err != nil {
		t.Fatal(err)
	}
	if err := backend.typeText(TypeInput{AppID: inspected.AppID, Identifier: entryID, Text: "typed by AT-SPI"}); err != nil {
		t.Fatal(err)
	}
	if len(session.clicked) != 1 || session.typed[linuxRefKey(entry)] != "typed by AT-SPI" {
		t.Fatalf("semantic actions were not applied: clicked=%v typed=%v", session.clicked, session.typed)
	}
	if _, err := backend.inspect(InspectInput{AppID: inspected.AppID, Identifier: entryID}); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxBackendRejectsAmbiguousExecutableAndForeignUID(t *testing.T) {
	uid := uint32(os.Getuid())
	rootA := accessibleRef{BusName: ":1.50", Path: linuxAccessibleRoot}
	rootB := accessibleRef{BusName: ":1.51", Path: linuxAccessibleRoot}
	foreign := accessibleRef{BusName: ":1.52", Path: linuxAccessibleRoot}
	base := &fakeLinuxSession{
		identities: map[string]fakeProcessIdentity{":1.50": {pid: 50, uid: uid}, ":1.51": {pid: 51, uid: uid}, ":1.52": {pid: 52, uid: uid + 1}},
		childRefs:  make(map[string][]accessibleRef),
		names:      make(map[string]string),
		roles:      make(map[string]string),
		values:     make(map[string]string),
		typed:      make(map[string]string),
	}

	base.apps = []accessibleRef{foreign}
	backend := fixtureLinuxBackend(base, int(uid), map[uint32]string{52: "/usr/bin/allowed-app"})
	_, err := backend.inspect(InspectInput{AppID: "/usr/bin/allowed-app"})
	if err == nil || errs.Normalize(err).Code != errs.Precondition || errs.Normalize(err).Reason != "desktop_app_unavailable" {
		t.Fatalf("foreign-UID app was accepted: %v", err)
	}

	base.apps = []accessibleRef{rootA, rootB}
	backend = fixtureLinuxBackend(base, int(uid), map[uint32]string{50: "/usr/bin/allowed-app", 51: "/usr/bin/allowed-app"})
	_, err = backend.inspect(InspectInput{AppID: "/usr/bin/allowed-app"})
	if err == nil || errs.Normalize(err).Code != errs.Conflict || errs.Normalize(err).Reason != "desktop_app_ambiguous" {
		t.Fatalf("ambiguous app instance was accepted: %v", err)
	}
}

func TestLinuxBackendReportsUnavailableWhenAccessibilityBusIsMissing(t *testing.T) {
	backend := linuxBackend{openSession: func(context.Context) (linuxATSPISession, error) {
		return nil, errors.New("no session or AT-SPI bus")
	}}
	err := backend.ready()
	if err == nil || errs.Normalize(err).Code != errs.Unavailable || errs.Normalize(err).Reason != "desktop_backend_unavailable" {
		t.Fatalf("missing AT-SPI bus did not report unavailable: %v", err)
	}
	if !strings.Contains(errs.Normalize(err).Message, "AT-SPI2") {
		t.Fatalf("unavailable diagnostic is not specific: %v", err)
	}
}

func TestLinuxControlIdentifierRejectsStalePIDAndForeignPath(t *testing.T) {
	if _, err := parseLinuxControlRef("atspi:0:/org/a11y/atspi/accessible/button"); err == nil {
		t.Fatal("zero PID accepted")
	}
	if _, err := parseLinuxControlRef("atspi:42:/org/a11y/atspi/null"); err == nil {
		t.Fatal("null object path accepted")
	}
	if _, err := parseLinuxControlRef("foreign:42:/org/a11y/atspi/accessible/button"); err == nil {
		t.Fatal("unrecognized identifier accepted")
	}
	if got := truncateLinuxText("abcdefghijklmnopqrstuvwxyz", 5); got != "abcde" {
		t.Fatalf("text cap=%q", got)
	}
}

func TestLinuxATSPILiveGTKFixture(t *testing.T) {
	appID := os.Getenv("UNIMI_COMPUTER_USE_ATSPI_APP")
	if appID == "" {
		t.Skip("set UNIMI_COMPUTER_USE_ATSPI_APP to the GTK fixture's canonical /proc/PID/exe path")
	}
	backend := newBackend().(linuxBackend)
	view, err := backend.inspect(InspectInput{AppID: appID})
	if err != nil {
		t.Fatalf("AT-SPI inspect failed: %v details=%v", err, errs.Normalize(err).Details)
	}
	buttonID := findLinuxControlID(view.Controls, "Computer Use fixture button")
	entryID := findLinuxControlID(view.Controls, "Computer Use fixture entry")
	if buttonID == "" || entryID == "" {
		t.Fatalf("GTK fixture controls missing: %+v", view.Controls)
	}
	if err := backend.click(ClickInput{AppID: appID, Identifier: buttonID}); err != nil {
		t.Fatalf("AT-SPI click failed: %v details=%v", err, errs.Normalize(err).Details)
	}
	view, err = backend.inspect(InspectInput{AppID: appID, Identifier: entryID})
	if err != nil || len(view.Controls) != 1 || view.Controls[0].Value == nil || *view.Controls[0].Value != "clicked" {
		details := errs.Normalize(err)
		t.Fatalf("GTK button click not visible through AT-SPI: %+v err=%v details=%v", view, err, details.Details)
	}
	if err := backend.typeText(TypeInput{AppID: appID, Identifier: entryID, Text: "typed by Unimi"}); err != nil {
		t.Fatalf("AT-SPI type failed: %v details=%v", err, errs.Normalize(err).Details)
	}
	view, err = backend.inspect(InspectInput{AppID: appID, Identifier: entryID})
	if err != nil || len(view.Controls) != 1 || view.Controls[0].Value == nil || *view.Controls[0].Value != "typed by Unimi" {
		details := errs.Normalize(err)
		t.Fatalf("GTK text replacement not visible through AT-SPI: %+v err=%v details=%v", view, err, details.Details)
	}
}

func findLinuxControlID(controls []Control, label string) string {
	for _, control := range controls {
		if control.Label == label {
			return control.Identifier
		}
	}
	return ""
}
