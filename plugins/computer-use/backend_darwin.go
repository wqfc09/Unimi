//go:build darwin && cgo

package computeruse

/*
#cgo LDFLAGS: -framework AppKit -framework ApplicationServices -framework CoreFoundation
#include <stdlib.h>
#include <ApplicationServices/ApplicationServices.h>
#include "ax_darwin.h"
*/
import "C"

import (
	"strings"
	"time"
	"unsafe"

	"github.com/wqfc09/unimi/core/contract/errs"
)

type darwinBackend struct{}

func newBackend() backend { return darwinBackend{} }

func (darwinBackend) ready() error {
	if !C.uc_trusted() {
		return errs.New(errs.PermissionDenied, "desktop_accessibility_denied", "运行 Unimi 的进程尚未获得 macOS 辅助功能授权")
	}
	return nil
}

func (darwinBackend) inspect(in InspectInput) (InspectOutput, error) {
	out := InspectOutput{AppID: in.AppID, Controls: []Control{}}
	var err error
	out.Truncated, err = walkApp(in.AppID, in.Identifier, func(element C.UCRef, identifier string) {
		role := axRead(element, C.UCRole)
		if role == nil {
			return
		}
		if protectedText(element, *role) {
			return
		}
		control := Control{Identifier: identifier, Role: *role}
		label := axRead(element, C.UCTitle)
		if label == nil || *label == "" {
			label = axRead(element, C.UCDescription)
		}
		if label != nil {
			control.Label = *label
		}
		control.Value = axRead(element, C.UCValue)
		out.Controls = append(out.Controls, control)
	})
	if err != nil {
		return InspectOutput{}, err
	}
	return out, nil
}

func (darwinBackend) click(in ClickInput) error {
	return withControl(in.AppID, in.Identifier, func(element C.UCRef) error {
		role := axRead(element, C.UCRole)
		if role == nil || protectedText(element, *role) {
			return errs.New(errs.Precondition, "desktop_action_unsupported", "该控件不支持此桌面动作")
		}
		return axActionError(C.uc_click(element))
	})
}

func (darwinBackend) typeText(in TypeInput) error {
	return withControl(in.AppID, in.Identifier, func(element C.UCRef) error {
		role := axRead(element, C.UCRole)
		if role == nil || (*role != "AXTextField" && *role != "AXTextArea" && *role != "AXComboBox") || protectedText(element, *role) {
			return errs.New(errs.Precondition, "desktop_control_not_editable", "该控件不支持替换普通文本")
		}
		text := C.CString(in.Text)
		defer C.free(unsafe.Pointer(text))
		if err := axActionError(C.uc_type(element, text)); err != nil {
			return err
		}
		// Chromium 先确认 AXSet，再由渲染进程更新字段；只观察，同一次输入不会重送。
		deadline := time.Now().Add(500 * time.Millisecond)
		for {
			if value := axRead(element, C.UCValue); value != nil && *value == in.Text {
				return nil
			}
			if time.Now().After(deadline) {
				return axUnknown("无法确认文本控件的当前值")
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
}

func protectedText(element C.UCRef, role string) bool {
	if role != "AXTextField" && role != "AXSecureTextField" {
		return false
	}
	subrole, status := axReadStatus(element, C.UCSubrole)
	switch status {
	case C.kAXErrorSuccess, C.kAXErrorNoValue, C.kAXErrorAttributeUnsupported:
		return role == "AXSecureTextField" || (subrole != nil && *subrole == "AXSecureTextField")
	default:
		return true
	}
}

func withControl(appID, identifier string, action func(C.UCRef) error) error {
	var match C.UCRef
	defer func() { C.uc_release(match) }()
	count := 0
	truncated, err := walkApp(appID, identifier, func(element C.UCRef, _ string) {
		count++
		if count == 1 {
			match = C.uc_retain(element)
		}
	})
	if err != nil {
		return err
	}
	if count > 1 {
		return errs.New(errs.Conflict, "desktop_control_ambiguous", "应用有多个控件使用相同标识")
	}
	if truncated {
		return errs.New(errs.Unavailable, "desktop_tree_incomplete", "无法完整核验目标控件的唯一性")
	}
	if count == 0 {
		return errs.New(errs.NotFound, "desktop_control_not_found", "应用窗口中没有指定控件")
	}
	return action(match)
}

type darwinApplication struct {
	ref C.UCRef
	pid C.int
}

func openDarwinApplication(appID string) (darwinApplication, error) {
	bundle := C.CString(appID)
	defer C.free(unsafe.Pointer(bundle))
	var app darwinApplication
	switch C.uc_find_app(bundle, &app.ref, &app.pid) {
	case 1:
		return darwinApplication{}, errs.New(errs.NotFound, "desktop_app_not_running", "指定应用没有在当前桌面会话中运行")
	case 2:
		return darwinApplication{}, errs.New(errs.Conflict, "desktop_app_ambiguous", "当前桌面会话中有多个相同标识的应用进程")
	default:
		return app, nil
	}
}

func (a darwinApplication) close() { C.uc_release(a.ref) }

// walkApp 只读取指定应用的窗口，跨进程元素不会进入结果或动作。
func walkApp(appID, identifier string, visit func(C.UCRef, string)) (bool, error) {
	const maxNodes = 256
	const domPrefix = "dom:"
	includeDOM := identifier == "" || strings.HasPrefix(identifier, domPrefix)
	deadline := time.Now().Add(4 * time.Second)
	app, err := openDarwinApplication(appID)
	if err != nil {
		return false, err
	}
	defer app.close()
	var windows C.UCRef
	status := C.uc_windows(app.ref, &windows)
	if status == C.kAXErrorNoValue || status == C.kAXErrorAttributeUnsupported {
		return false, nil
	}
	if status != C.kAXErrorSuccess {
		return false, errs.New(errs.Unavailable, "desktop_app_unavailable", "无法读取指定应用的窗口")
	}

	var queue []C.UCRef
	truncated := false
	appendElements := func(array C.UCRef) {
		defer C.uc_release(array)
		count := int(C.uc_count(array))
		remaining := maxNodes - len(queue)
		if count > remaining {
			count = remaining
			truncated = true
		}
		for i := range count {
			if element := C.uc_at(array, C.int(i)); element != 0 {
				queue = append(queue, element)
			}
		}
	}
	appendElements(windows)
	defer func() {
		for _, element := range queue {
			C.uc_release(element)
		}
	}()
	for i := 0; i < len(queue); i++ {
		if time.Now().After(deadline) {
			return true, nil
		}
		element := queue[i]
		if !C.uc_owned_by(element, app.pid) {
			continue
		}
		id, status := axReadStatus(element, C.UCIdentifier)
		switch status {
		case C.kAXErrorSuccess, C.kAXErrorNoValue, C.kAXErrorAttributeUnsupported:
			if (id == nil || *id == "") && includeDOM {
				domID, status := axReadStatus(element, C.UCDOMIdentifier)
				switch status {
				case C.kAXErrorSuccess, C.kAXErrorNoValue, C.kAXErrorAttributeUnsupported:
					if domID != nil && *domID != "" {
						qualified := domPrefix + *domID
						id = &qualified
					}
				default:
					truncated = true
				}
			} else if id != nil && strings.HasPrefix(*id, domPrefix) {
				// 此命名空间只匹配网页标识，保留两个来源的边界。
				id = nil
			}
		default:
			truncated = true
		}
		if id != nil && *id != "" && len(*id) <= 256 && (identifier == "" || identifier == *id) {
			visit(element, *id)
		}
		var children C.UCRef
		switch C.uc_children(element, &children) {
		case C.kAXErrorSuccess:
			appendElements(children)
		case C.kAXErrorNoValue, C.kAXErrorAttributeUnsupported:
		default:
			truncated = true
		}
	}
	return truncated, nil
}

func axRead(element C.UCRef, key C.enum_UCAttribute) *string {
	value, _ := axReadStatus(element, key)
	return value
}

func axReadStatus(element C.UCRef, key C.enum_UCAttribute) (*string, C.int) {
	var status C.int
	text := C.uc_string(element, key, &status)
	if text == nil {
		return nil, status
	}
	defer C.free(unsafe.Pointer(text))
	value := C.GoString(text)
	return &value, status
}

func axActionError(status C.int) error {
	switch status {
	case C.kAXErrorSuccess:
		return nil
	case C.kAXErrorActionUnsupported, C.kAXErrorAttributeUnsupported, C.kAXErrorNotImplemented:
		return errs.New(errs.Precondition, "desktop_action_unsupported", "指定控件不支持该动作")
	case C.kAXErrorAPIDisabled:
		return errs.New(errs.PermissionDenied, "desktop_accessibility_denied", "运行 Unimi 的进程尚未获得 macOS 辅助功能授权")
	case C.kAXErrorInvalidUIElement:
		return errs.New(errs.Conflict, "desktop_control_changed", "执行前控件已经改变")
	default:
		return axUnknown("无法确认应用是否已执行桌面操作")
	}
}

func axUnknown(message string) error {
	failure := errs.New(errs.UnknownOutcome, "desktop_action_unconfirmed", message)
	failure.SideEffect = errs.SideEffectPossible
	return failure
}
