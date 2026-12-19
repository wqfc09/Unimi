package computeruse

import (
	"context"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type recordedBackend struct{ calls []string }

func (r *recordedBackend) ready() error {
	r.calls = append(r.calls, "ready")
	return nil
}

func (r *recordedBackend) inspect(in InspectInput) (InspectOutput, error) {
	r.calls = append(r.calls, "inspect:"+in.AppID)
	return InspectOutput{AppID: in.AppID}, nil
}

func (r *recordedBackend) click(in ClickInput) error {
	r.calls = append(r.calls, "click:"+in.Identifier)
	return nil
}

func (r *recordedBackend) typeText(in TypeInput) error {
	r.calls = append(r.calls, "type:"+in.Identifier)
	return nil
}

func TestDesktopAuthorizationPrecedesNativeAccess(t *testing.T) {
	const allowed = "com.unimi.demo"
	ctx := context.Background()
	denied := true
	m, err := New(Config{AllowedApps: []string{allowed}, Authorize: func(context.Context) error {
		if denied {
			return errs.New(errs.PermissionDenied, "not_local_owner", "unit test denial")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	native := &recordedBackend{}
	m.native = native
	if _, err := m.inspect(ctx, InspectInput{AppID: allowed}, nil); err == nil || errs.Normalize(err).Reason != "not_local_owner" {
		t.Fatalf("allowed app bypassed caller authorization: %v", err)
	}
	denied = false
	if _, err := m.click(ctx, ClickInput{AppID: "com.other.demo", Identifier: "control"}, nil); err == nil || errs.Normalize(err).Reason != "desktop_app_denied" {
		t.Fatalf("unconfigured app bypassed target authorization: %v", err)
	}
	if len(native.calls) != 0 {
		t.Fatalf("a denied request reached the operating system: %v", native.calls)
	}
	if output, err := m.typeText(ctx, TypeInput{AppID: allowed, Identifier: "message", Text: "sample"}, nil); err != nil || !output.(ActionOutput).Applied || len(native.calls) != 2 || native.calls[1] != "type:message" {
		t.Fatalf("authorized action did not reach the target: %v %v %v", output, err, native.calls)
	}
}
