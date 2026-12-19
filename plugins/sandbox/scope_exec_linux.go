package sandbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// runLinuxScopeExec 仅运行只读可信 helper；控制 FD 在任何调用者命令执行前关闭。
func runLinuxScopeExec(args []string) error {
	if len(args) < 3 || args[1] != "--" || args[0] == "" || args[2] == "" {
		return fmt.Errorf("usage: unimi-sandbox scope-exec UNIT -- COMMAND [ARGS...]")
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("protect scope launcher memory: %w", err)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: linuxScopeSocket, Net: "unix"})
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := json.NewEncoder(conn).Encode(linuxScopeRequest{Op: "enter", Unit: args[0]}); err != nil {
		return err
	}
	payload, ancillary := make([]byte, 1024), make([]byte, unix.CmsgSpace(4))
	n, oobn, flags, _, err := conn.ReadMsgUnix(payload, ancillary)
	if err != nil {
		return err
	}
	messages, err := unix.ParseSocketControlMessage(ancillary[:oobn])
	if err != nil {
		return err
	}
	var descriptors []int
	for _, message := range messages {
		rights, err := unix.ParseUnixRights(&message)
		if err != nil {
			for _, fd := range descriptors {
				unix.Close(fd)
			}
			return err
		}
		descriptors = append(descriptors, rights...)
	}
	if flags&unix.MSG_CTRUNC != 0 || len(descriptors) != 1 {
		for _, fd := range descriptors {
			unix.Close(fd)
		}
		return fmt.Errorf("scope entry denied or control descriptor missing: %s", payload[:n])
	}
	control := descriptors[0]
	unix.CloseOnExec(control)
	var entry struct {
		Enter bool `json:"enter"`
	}
	if err := json.NewDecoder(io.MultiReader(bytes.NewReader(payload[:n]), conn)).Decode(&entry); err != nil || !entry.Enter {
		unix.Close(control)
		return fmt.Errorf("invalid scope entry response")
	}
	_, writeErr := unix.Write(control, []byte("0"))
	closeErr := unix.Close(control)
	if writeErr != nil {
		return fmt.Errorf("scope self-migration failed: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("scope control descriptor close failed: %w", closeErr)
	}
	if err := json.NewEncoder(conn).Encode(struct {
		Entered bool `json:"entered"`
	}{true}); err != nil {
		return err
	}
	var response linuxScopeResponse
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&response); err != nil {
		return err
	}
	if !response.OK {
		return fmt.Errorf("scope entry not confirmed: %s", response.Error)
	}
	if err := conn.Close(); err != nil {
		return err
	}
	executable, err := exec.LookPath(args[2])
	if err != nil {
		return err
	}
	return syscall.Exec(executable, args[2:], os.Environ())
}
