//go:build linux

package computeruse

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	dbus "github.com/godbus/dbus/v5"
	"github.com/wqfc09/unimi/core/contract/errs"
)

const (
	linuxA11YBusAddressEnv = "AT_SPI_BUS_ADDRESS"
	linuxA11YBusName       = "org.a11y.Bus"
	linuxA11YBusPath       = dbus.ObjectPath("/org/a11y/bus")
	linuxRegistryName      = "org.a11y.atspi.Registry"
	linuxAccessibleRoot    = dbus.ObjectPath("/org/a11y/atspi/accessible/root")
	linuxAccessibleIface   = "org.a11y.atspi.Accessible"
	linuxActionIface       = "org.a11y.atspi.Action"
	linuxEditableTextIface = "org.a11y.atspi.EditableText"
	linuxPropertiesIface   = "org.freedesktop.DBus.Properties"
	linuxDBusName          = "org.freedesktop.DBus"
	linuxDBusPath          = dbus.ObjectPath("/org/freedesktop/DBus")
	linuxDesktopTimeout    = 8 * time.Second
	linuxMaxTreeDepth      = 24
	linuxMaxControls       = 200
	linuxMaxTextValue      = 256
)

type linuxBackend struct {
	openSession func(context.Context) (linuxATSPISession, error)
	currentUID  func() int
	executable  func(uint32) (string, error)
}

type linuxATSPISession interface {
	applications(context.Context) ([]accessibleRef, error)
	processIdentity(context.Context, string) (uint32, uint32, error)
	name(context.Context, accessibleRef) (string, error)
	role(context.Context, accessibleRef) (string, error)
	children(context.Context, accessibleRef) ([]accessibleRef, error)
	text(context.Context, accessibleRef) (string, error)
	click(context.Context, accessibleRef) error
	typeText(context.Context, accessibleRef, string) error
	close() error
}

type accessibleRef struct {
	BusName string
	Path    dbus.ObjectPath
}

type linuxApp struct {
	root accessibleRef
	pid  uint32
	uid  uint32
}

type linuxControlRef struct {
	pid  uint32
	path dbus.ObjectPath
}

func newBackend() backend {
	return linuxBackend{
		openSession: openLinuxATSPISession,
		currentUID:  os.Getuid,
		executable:  linuxProcessExecutable,
	}
}

func (b linuxBackend) ready() error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxDesktopTimeout)
	defer cancel()
	session, err := b.openSession(ctx)
	if err != nil {
		return linuxDesktopUnavailable(err)
	}
	defer session.close()
	if _, err := session.applications(ctx); err != nil {
		return linuxDesktopUnavailable(err)
	}
	return nil
}

func (b linuxBackend) inspect(in InspectInput) (InspectOutput, error) {
	ctx, cancel := context.WithTimeout(context.Background(), linuxDesktopTimeout)
	defer cancel()
	session, app, err := b.openApp(ctx, in.AppID)
	if err != nil {
		return InspectOutput{}, err
	}
	defer session.close()

	if in.Identifier != "" {
		ref, err := b.findControl(ctx, session, app, in.Identifier)
		if err != nil {
			return InspectOutput{}, err
		}
		control, err := readLinuxControl(ctx, session, app, ref)
		if err != nil {
			return InspectOutput{}, err
		}
		return InspectOutput{AppID: in.AppID, Controls: []Control{control}}, nil
	}

	controls := make([]Control, 0, 32)
	truncated := false
	if err := walkLinuxControls(ctx, session, app, app.root, 0, &controls, &truncated); err != nil {
		return InspectOutput{}, err
	}
	return InspectOutput{AppID: in.AppID, Controls: controls, Truncated: truncated}, nil
}

func (b linuxBackend) click(in ClickInput) error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxDesktopTimeout)
	defer cancel()
	session, app, err := b.openApp(ctx, in.AppID)
	if err != nil {
		return err
	}
	defer session.close()
	ref, err := b.findControl(ctx, session, app, in.Identifier)
	if err != nil {
		return err
	}
	if err := session.click(ctx, ref); err != nil {
		return errs.Wrap(err, errs.Precondition, "desktop_action_failed", "辅助功能控件没有完成点击操作")
	}
	return nil
}

func (b linuxBackend) typeText(in TypeInput) error {
	ctx, cancel := context.WithTimeout(context.Background(), linuxDesktopTimeout)
	defer cancel()
	session, app, err := b.openApp(ctx, in.AppID)
	if err != nil {
		return err
	}
	defer session.close()
	ref, err := b.findControl(ctx, session, app, in.Identifier)
	if err != nil {
		return err
	}
	if err := session.typeText(ctx, ref, in.Text); err != nil {
		return errs.Wrap(err, errs.Precondition, "desktop_text_rejected", "辅助功能控件没有接受文本替换")
	}
	return nil
}

func (b linuxBackend) openApp(ctx context.Context, appID string) (linuxATSPISession, linuxApp, error) {
	if !filepath.IsAbs(appID) || filepath.Clean(appID) != appID {
		return nil, linuxApp{}, errs.New(errs.InvalidInput, "desktop_app_id_invalid", "Linux app_id 必须是规范的绝对可执行文件路径")
	}
	session, err := b.openSession(ctx)
	if err != nil {
		return nil, linuxApp{}, linuxDesktopUnavailable(err)
	}
	app, err := b.findApp(ctx, session, appID)
	if err != nil {
		_ = session.close()
		return nil, linuxApp{}, err
	}
	return session, app, nil
}

func (b linuxBackend) findApp(ctx context.Context, session linuxATSPISession, appID string) (linuxApp, error) {
	apps, err := session.applications(ctx)
	if err != nil {
		return linuxApp{}, linuxDesktopUnavailable(err)
	}
	currentUID := uint32(b.currentUID())
	matches := make([]linuxApp, 0, 1)
	for _, root := range apps {
		if root.BusName == "" || !root.Path.IsValid() || root.Path == "/org/a11y/atspi/null" {
			continue
		}
		pid, uid, err := session.processIdentity(ctx, root.BusName)
		if err != nil || pid == 0 || uid != currentUID {
			continue
		}
		executable, err := b.executable(pid)
		if err != nil || executable != appID {
			continue
		}
		matches = append(matches, linuxApp{root: root, pid: pid, uid: uid})
	}
	switch len(matches) {
	case 0:
		return linuxApp{}, errs.New(errs.Precondition, "desktop_app_unavailable", "允许的 Linux 应用当前没有同 UID 的 AT-SPI 应用根")
	case 1:
		return matches[0], nil
	default:
		return linuxApp{}, errs.New(errs.Conflict, "desktop_app_ambiguous", "同一可执行文件对应多个 AT-SPI 应用实例，不能确定目标")
	}
}

func (b linuxBackend) findControl(ctx context.Context, session linuxATSPISession, app linuxApp, identifier string) (accessibleRef, error) {
	control, err := parseLinuxControlRef(identifier)
	if err != nil {
		return accessibleRef{}, err
	}
	if control.pid != app.pid {
		return accessibleRef{}, errs.New(errs.Precondition, "desktop_control_stale", "控件标识不属于当前应用进程")
	}
	if control.path == app.root.Path {
		return app.root, nil
	}
	if found, err := findLinuxDescendant(ctx, session, app, app.root, control.path, 0); err != nil {
		return accessibleRef{}, err
	} else if found {
		return accessibleRef{BusName: app.root.BusName, Path: control.path}, nil
	}
	return accessibleRef{}, errs.New(errs.Precondition, "desktop_control_stale", "控件标识已经失效或不属于当前应用")
}

func walkLinuxControls(ctx context.Context, session linuxATSPISession, app linuxApp, parent accessibleRef, depth int, controls *[]Control, truncated *bool) error {
	if depth >= linuxMaxTreeDepth || len(*controls) >= linuxMaxControls {
		*truncated = true
		return nil
	}
	children, err := session.children(ctx, parent)
	if err != nil {
		return errs.Wrap(err, errs.Unavailable, "desktop_tree_unavailable", "无法读取 Linux 应用辅助功能树")
	}
	for _, child := range children {
		if child.BusName != app.root.BusName || child.Path == "/org/a11y/atspi/null" || !child.Path.IsValid() {
			continue
		}
		if len(*controls) >= linuxMaxControls {
			*truncated = true
			return nil
		}
		control, err := readLinuxControl(ctx, session, app, child)
		if err != nil {
			return err
		}
		*controls = append(*controls, control)
		if depth+1 < linuxMaxTreeDepth {
			if err := walkLinuxControls(ctx, session, app, child, depth+1, controls, truncated); err != nil {
				return err
			}
		} else {
			*truncated = true
		}
	}
	return nil
}

func readLinuxControl(ctx context.Context, session linuxATSPISession, app linuxApp, ref accessibleRef) (Control, error) {
	label, err := session.name(ctx, ref)
	if err != nil {
		return Control{}, errs.Wrap(err, errs.Unavailable, "desktop_control_unavailable", "无法读取辅助功能控件名称")
	}
	role, err := session.role(ctx, ref)
	if err != nil {
		return Control{}, errs.Wrap(err, errs.Unavailable, "desktop_control_unavailable", "无法读取辅助功能控件类型")
	}
	control := Control{Identifier: linuxControlIdentifier(app.pid, ref.Path), Role: role, Label: label}
	if role != "" && !strings.Contains(strings.ToLower(role), "password") && (role == "entry" || strings.Contains(strings.ToLower(role), "text")) {
		value, err := session.text(ctx, ref)
		if err == nil && value != "" {
			control.Value = linuxStringPointer(truncateLinuxText(value, linuxMaxTextValue))
		}
	}
	return control, nil
}

func findLinuxDescendant(ctx context.Context, session linuxATSPISession, app linuxApp, parent accessibleRef, target dbus.ObjectPath, depth int) (bool, error) {
	if depth >= linuxMaxTreeDepth {
		return false, nil
	}
	children, err := session.children(ctx, parent)
	if err != nil {
		return false, errs.Wrap(err, errs.Unavailable, "desktop_tree_unavailable", "无法定位辅助功能控件")
	}
	for _, child := range children {
		if child.BusName != app.root.BusName || child.Path == "/org/a11y/atspi/null" || !child.Path.IsValid() {
			continue
		}
		if child.Path == target {
			return true, nil
		}
		found, err := findLinuxDescendant(ctx, session, app, child, target, depth+1)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func linuxControlIdentifier(pid uint32, path dbus.ObjectPath) string {
	return fmt.Sprintf("atspi:%d:%s", pid, path)
}

func parseLinuxControlRef(identifier string) (linuxControlRef, error) {
	if !strings.HasPrefix(identifier, "atspi:") {
		return linuxControlRef{}, errs.New(errs.InvalidInput, "desktop_identifier_invalid", "Linux 控件标识必须来自 AT-SPI 检查结果")
	}
	pidText, pathText, ok := strings.Cut(strings.TrimPrefix(identifier, "atspi:"), ":")
	if !ok || pathText == "" {
		return linuxControlRef{}, errs.New(errs.InvalidInput, "desktop_identifier_invalid", "Linux 控件标识格式无效")
	}
	pid, err := strconv.ParseUint(pidText, 10, 32)
	path := dbus.ObjectPath(pathText)
	if err != nil || pid == 0 || !path.IsValid() || path == "/org/a11y/atspi/null" {
		return linuxControlRef{}, errs.New(errs.InvalidInput, "desktop_identifier_invalid", "Linux 控件标识格式无效")
	}
	return linuxControlRef{pid: uint32(pid), path: path}, nil
}

func truncateLinuxText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func linuxStringPointer(value string) *string { return &value }

func linuxProcessExecutable(pid uint32) (string, error) {
	if pid == 0 {
		return "", fmt.Errorf("application process id is empty")
	}
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) || strings.HasSuffix(path, " (deleted)") {
		return "", fmt.Errorf("application executable path is not stable")
	}
	return path, nil
}

func linuxDesktopUnavailable(err error) error {
	failure := errs.New(errs.Unavailable, "desktop_backend_unavailable", "Linux AT-SPI2 无障碍总线不可用")
	if err != nil {
		failure.With("reason", err.Error())
	}
	return failure
}

type linuxDBusSession struct {
	conn *dbus.Conn
}

func openLinuxATSPISession(ctx context.Context) (linuxATSPISession, error) {
	if address := strings.TrimSpace(os.Getenv(linuxA11YBusAddressEnv)); address != "" {
		conn, err := dbus.Connect(address, dbus.WithContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("connect to the AT-SPI2 bus: %w", err)
		}
		return &linuxDBusSession{conn: conn}, nil
	}

	sessionBus, err := dbus.ConnectSessionBus(dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to the session D-Bus: %w", err)
	}
	var address string
	call := sessionBus.Object(linuxA11YBusName, linuxA11YBusPath).CallWithContext(ctx, "org.a11y.Bus.GetAddress", 0)
	if call.Err != nil {
		_ = sessionBus.Close()
		return nil, fmt.Errorf("request the AT-SPI2 bus address: %w", call.Err)
	}
	if err := call.Store(&address); err != nil {
		_ = sessionBus.Close()
		return nil, fmt.Errorf("decode the AT-SPI2 bus address: %w", err)
	}
	_ = sessionBus.Close()
	if strings.TrimSpace(address) == "" {
		return nil, fmt.Errorf("org.a11y.Bus.GetAddress returned an empty address")
	}
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to the AT-SPI2 bus: %w", err)
	}
	return &linuxDBusSession{conn: conn}, nil
}

func (s *linuxDBusSession) applications(ctx context.Context) ([]accessibleRef, error) {
	root := s.conn.Object(linuxRegistryName, linuxAccessibleRoot)
	call := root.CallWithContext(ctx, linuxAccessibleIface+".GetChildren", 0)
	if call.Err != nil {
		return nil, fmt.Errorf("call AT-SPI2 Registry.GetChildren: %w", call.Err)
	}
	var children []accessibleRef
	if err := call.Store(&children); err != nil {
		return nil, fmt.Errorf("decode AT-SPI2 application references: %w", err)
	}
	return children, nil
}

func (s *linuxDBusSession) processIdentity(ctx context.Context, busName string) (uint32, uint32, error) {
	bus := s.conn.Object(linuxDBusName, linuxDBusPath)
	pidCall := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, busName)
	if pidCall.Err != nil {
		return 0, 0, pidCall.Err
	}
	var pid uint32
	if err := pidCall.Store(&pid); err != nil {
		return 0, 0, err
	}
	uidCall := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixUser", 0, busName)
	if uidCall.Err != nil {
		return 0, 0, uidCall.Err
	}
	var uid uint32
	if err := uidCall.Store(&uid); err != nil {
		return 0, 0, err
	}
	return pid, uid, nil
}

func (s *linuxDBusSession) name(ctx context.Context, ref accessibleRef) (string, error) {
	return s.stringProperty(ctx, ref, linuxAccessibleIface, "Name")
}

func (s *linuxDBusSession) role(ctx context.Context, ref accessibleRef) (string, error) {
	obj := s.conn.Object(ref.BusName, ref.Path)
	call := obj.CallWithContext(ctx, linuxAccessibleIface+".GetRoleName", 0)
	var role string
	if call.Err == nil && call.Store(&role) == nil && role != "" {
		return role, nil
	}
	call = obj.CallWithContext(ctx, linuxAccessibleIface+".GetRole", 0)
	if call.Err != nil {
		return "", call.Err
	}
	var number uint32
	if err := call.Store(&number); err != nil {
		return "", err
	}
	return fmt.Sprintf("role_%d", number), nil
}

func (s *linuxDBusSession) children(ctx context.Context, ref accessibleRef) ([]accessibleRef, error) {
	call := s.conn.Object(ref.BusName, ref.Path).CallWithContext(ctx, linuxAccessibleIface+".GetChildren", 0)
	if call.Err != nil {
		return nil, call.Err
	}
	var children []accessibleRef
	if err := call.Store(&children); err != nil {
		return nil, err
	}
	return children, nil
}

func (s *linuxDBusSession) text(ctx context.Context, ref accessibleRef) (string, error) {
	call := s.conn.Object(ref.BusName, ref.Path).CallWithContext(ctx, "org.a11y.atspi.Text.GetText", 0, int32(0), int32(-1))
	if call.Err != nil {
		return "", call.Err
	}
	var value string
	if err := call.Store(&value); err != nil {
		return "", err
	}
	return value, nil
}

func (s *linuxDBusSession) click(ctx context.Context, ref accessibleRef) error {
	obj := s.conn.Object(ref.BusName, ref.Path)
	count, err := s.int32Property(ctx, ref, linuxActionIface, "NActions")
	if err != nil {
		return fmt.Errorf("AT-SPI Action interface is unavailable: %w", err)
	}
	for _, desired := range []string{"click", "press", "activate"} {
		for index := int32(0); index < count; index++ {
			call := obj.CallWithContext(ctx, linuxActionIface+".GetName", 0, index)
			if call.Err != nil {
				return call.Err
			}
			var name string
			if err := call.Store(&name); err != nil {
				return err
			}
			if !strings.EqualFold(name, desired) {
				continue
			}
			action := obj.CallWithContext(ctx, linuxActionIface+".DoAction", 0, index)
			if action.Err != nil {
				return action.Err
			}
			var applied bool
			if err := action.Store(&applied); err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("AT-SPI action %q returned false", name)
			}
			return nil
		}
	}
	return fmt.Errorf("AT-SPI control exposes no click, press, or activate action")
}

func (s *linuxDBusSession) typeText(ctx context.Context, ref accessibleRef, text string) error {
	call := s.conn.Object(ref.BusName, ref.Path).CallWithContext(ctx, linuxEditableTextIface+".SetTextContents", 0, text)
	if call.Err != nil {
		return call.Err
	}
	var applied bool
	if err := call.Store(&applied); err != nil {
		return err
	}
	if !applied {
		return fmt.Errorf("AT-SPI EditableText.SetTextContents returned false")
	}
	return nil
}

func (s *linuxDBusSession) stringProperty(ctx context.Context, ref accessibleRef, iface, property string) (string, error) {
	call := s.conn.Object(ref.BusName, ref.Path).CallWithContext(ctx, linuxPropertiesIface+".Get", 0, iface, property)
	if call.Err != nil {
		return "", call.Err
	}
	var value dbus.Variant
	if err := call.Store(&value); err != nil {
		return "", err
	}
	text, ok := value.Value().(string)
	if !ok {
		return "", fmt.Errorf("D-Bus property %s.%s has unexpected type", iface, property)
	}
	return text, nil
}

func (s *linuxDBusSession) int32Property(ctx context.Context, ref accessibleRef, iface, property string) (int32, error) {
	call := s.conn.Object(ref.BusName, ref.Path).CallWithContext(ctx, linuxPropertiesIface+".Get", 0, iface, property)
	if call.Err != nil {
		return 0, call.Err
	}
	var value dbus.Variant
	if err := call.Store(&value); err != nil {
		return 0, err
	}
	count, ok := value.Value().(int32)
	if !ok {
		return 0, fmt.Errorf("D-Bus property %s.%s has unexpected type", iface, property)
	}
	return count, nil
}

func (s *linuxDBusSession) close() error { return s.conn.Close() }

var _ backend = linuxBackend{}
var _ linuxATSPISession = (*linuxDBusSession)(nil)
