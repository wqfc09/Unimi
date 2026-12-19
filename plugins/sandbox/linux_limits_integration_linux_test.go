//go:build sandboxintegration

package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
)

// TestLinuxSupervisorLimits 以 64 MiB 专属内存上限与最多 32 个内核任务验证限制。
func TestLinuxSupervisorLimits(t *testing.T) {
	if mode := os.Getenv("UNIMI_LIMIT_TEST_MODE"); mode != "" {
		runLinuxLimitTestWorker(mode)
		return
	}
	for _, name := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must identify an absolute fixture path created for this run", name)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"memory", "pids"} {
		t.Run(mode, func(t *testing.T) {
			root, err := os.MkdirTemp("", "unimi-limits-integration-")
			if err != nil {
				t.Fatal(err)
			}
			cleaned := false
			t.Cleanup(func() {
				if cleaned {
					if err := os.RemoveAll(root); err != nil {
						t.Error(err)
					}
				} else {
					t.Logf("retained limit-test fixture for reconciliation: %s", root)
				}
			})
			work, control := filepath.Join(root, "work"), filepath.Join(root, "control")
			for _, path := range []string{work, control} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: control}
			spec := role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{work}, Workdir: work}, Network: role.NetSpec{Policy: "none"}, Limits: role.Limits{MemoryBytes: 64 << 20, Processes: 32}}
			h, createErr := CreateLinuxSupervisor(ctx, cfg, spec)
			if h.ID != "" {
				data := fmt.Sprintf("id=%s\nsocket=%s\npid=%d\n", h.ID, h.Socket, h.PID)
				if err := os.WriteFile(filepath.Join(control, "handle.txt"), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				defer func() {
					cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := StopLinuxSupervisor(cleanup, h, 2*time.Second); err != nil {
						t.Errorf("test tree stop unconfirmed; retain fixture: %v", err)
						return
					}
					observed, err := InspectLinuxSupervisor(cleanup, h)
					if err != nil || observed.Alive || len(observed.Processes) != 0 {
						t.Errorf("test tree not confirmed empty: %+v %v", observed, err)
						return
					}
					if err := CloseLinuxSupervisor(cleanup, h); err != nil {
						t.Errorf("test cgroup close failed: %v", err)
						return
					}
					cleaned = true
				}()
			}
			if createErr != nil {
				t.Fatal(createErr)
			}
			cgroup := filepath.Join(cfg.CgroupParent, "unimi-"+h.ID)
			for name, want := range map[string]string{"memory.max": "67108864", "pids.max": "32"} {
				data, err := os.ReadFile(filepath.Join(cgroup, name))
				if err != nil || strings.TrimSpace(string(data)) != want {
					t.Fatalf("limit must be effective before Start: %s=%q err=%v", name, data, err)
				}
			}
			beforeMemory := linuxLimitTestEvents(t, filepath.Join(cgroup, "memory.events"))
			beforePids := linuxLimitTestEvents(t, filepath.Join(cgroup, "pids.events"))
			if _, err := StartLinuxSupervisor(ctx, h, []string{executable, "-test.run=^TestLinuxSupervisorLimits$"}, map[string]string{"UNIMI_LIMIT_TEST_MODE": mode, "UNIMI_LIMIT_TEST_EXE": executable, "UNIMI_LIMIT_TEST_WORK": work, "GOMAXPROCS": "1"}); err != nil {
				t.Fatal(err)
			}
			eventsPath := filepath.Join(cgroup, "memory.events")
			before := beforeMemory
			if mode == "pids" {
				eventsPath, before = filepath.Join(cgroup, "pids.events"), beforePids
			}
			deadline := time.Now().Add(6 * time.Second)
			for {
				current := linuxLimitTestEvents(t, eventsPath)
				if current["max"] > before["max"] {
					break
				}
				if time.Now().After(deadline) {
					log, _ := os.ReadFile(filepath.Join(filepath.Dir(h.Socket), "worker.log"))
					t.Fatalf("%s did not hit the delegated child limit: events=%v worker=%s", mode, current, log)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := StopLinuxSupervisor(ctx, h, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			afterMemory := linuxLimitTestEvents(t, filepath.Join(cgroup, "memory.events"))
			afterPids := linuxLimitTestEvents(t, filepath.Join(cgroup, "pids.events"))
			t.Logf("%s limit evidence: memory.events before=%v after=%v; pids.events before=%v after=%v", mode, beforeMemory, afterMemory, beforePids, afterPids)
			if mode == "pids" && afterMemory["oom_kill"] != beforeMemory["oom_kill"] {
				t.Fatal("PID test also triggered a memory OOM kill; PID evidence must be evaluated separately")
			}
		})
	}
}

func linuxLimitTestEvents(t *testing.T, path string) map[string]int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("invalid test cgroup events: %s", path)
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		events[fields[0]] = value
	}
	if _, ok := events["max"]; !ok {
		t.Fatalf("test cgroup events lacks max: %s", path)
	}
	return events
}

func runLinuxLimitTestWorker(mode string) {
	work := os.Getenv("UNIMI_LIMIT_TEST_WORK")
	if mode == "memory" {
		// 只在已配置 64 MiB 的专属 cgroup 内触碰这段有限匿名内存。
		memory, err := syscall.Mmap(-1, 0, 80<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bounded anonymous memory allocation failed:", err)
			os.Exit(2)
		}
		for {
			for offset := 0; offset < len(memory); offset += os.Getpagesize() {
				memory[offset]++
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if mode == "pids" {
		// 串行最多尝试 12 个静态测试子进程，不创建无界进程树。
		for attempt := 0; attempt < 12; attempt++ {
			cmd := exec.Command(os.Getenv("UNIMI_LIMIT_TEST_EXE"), "-test.run=^TestLinuxSupervisorLimits$")
			cmd.Env = append(os.Environ(), "UNIMI_LIMIT_TEST_MODE=leaf")
			if err := cmd.Start(); err != nil {
				if err := os.WriteFile(filepath.Join(work, "pids-refused"), []byte(err.Error()), 0600); err != nil {
					os.Exit(2)
				}
				break
			}
			go func() { _ = cmd.Wait() }()
			ready := filepath.Join(work, "leaf-"+strconv.Itoa(cmd.Process.Pid))
			deadline := time.Now().Add(300 * time.Millisecond)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	} else if mode == "leaf" {
		if err := os.WriteFile(filepath.Join(work, "leaf-"+strconv.Itoa(os.Getpid())), []byte("ready"), 0600); err != nil {
			os.Exit(2)
		}
	} else {
		os.Exit(2)
	}
	for {
		time.Sleep(time.Minute)
	}
}
