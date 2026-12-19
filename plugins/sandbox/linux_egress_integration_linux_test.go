//go:build sandboxintegration

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/sandbox"
	"github.com/wqfc09/unimi/plugins/sandbox/egress"
)

type linuxEgressFixtureReport struct {
	ProxyStatus              int  `json:"proxy_status"`
	DirectDenied             bool `json:"direct_denied"`
	ProxyEnvironment         bool `json:"proxy_environment"`
	RuntimeCredentialPresent bool `json:"runtime_credential_present"`
}

// TestLinuxEgressIsolation 只操作调用者指定的本次专属委派 cgroup 与临时目录。
func TestLinuxEgressIsolation(t *testing.T) {
	switch os.Getenv("UNIMI_EGRESS_FIXTURE_MODE") {
	case "client":
		if err := runLinuxEgressFixtureClient(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	case "worker":
		if err := runLinuxEgressFixtureWorker(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	for _, name := range []string{"UNIMI_BWRAP_PATH", "UNIMI_SUPERVISOR_PATH", "UNIMI_CGROUP_PARENT"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("%s must identify this run's absolute-path test fixture", name)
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
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("egress-ok")) }))
	defer target.Close()
	for _, scenario := range []string{"public-default-deny", "public-allow", "unimi-deny", "unimi-allow"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := os.MkdirTemp("", "unimi-egress-integration-")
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
					t.Logf("retained fixture for reconciliation: %s", root)
				}
			})
			for _, name := range []string{"control", "work"} {
				if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			client := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxEgressIsolation$")
			client.Env = append(os.Environ(), "UNIMI_EGRESS_FIXTURE_MODE=client", "UNIMI_EGRESS_FIXTURE_ROOT="+root, "UNIMI_EGRESS_FIXTURE_EXE="+executable, "UNIMI_EGRESS_FIXTURE_TARGET="+target.URL, "UNIMI_EGRESS_FIXTURE_SCENARIO="+scenario)
			client.WaitDelay = time.Second
			output, clientErr := client.CombinedOutput()
			data, err := os.ReadFile(filepath.Join(root, "control", "handle.json"))
			if err != nil {
				t.Fatalf("client failed %v; handle unavailable %v\n%s", clientErr, err, output)
			}
			var handle role.Handle
			if err := json.Unmarshal(data, &handle); err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if closed {
					return
				}
				cleanup, cancel := context.WithTimeout(context.Background(), 6*time.Second)
				defer cancel()
				if err := StopLinuxSupervisor(cleanup, handle, 3*time.Second); err != nil {
					t.Errorf("cleanup Stop failed: %v", err)
					return
				}
				if err := CloseLinuxSupervisor(cleanup, handle); err != nil {
					t.Errorf("cleanup Close failed: %v", err)
					return
				}
				cleaned = true
			}()
			if clientErr != nil {
				workerLog, logErr := os.ReadFile(filepath.Join(filepath.Dir(handle.Socket), "worker.log"))
				t.Fatalf("client failed: %v\n%s\nworker log (%v): %s", clientErr, output, logErr, workerLog)
			}
			observed, err := InspectLinuxSupervisor(ctx, handle)
			if err != nil || !observed.Alive || len(observed.Processes) < 2 {
				t.Fatalf("worker or relay did not survive client exit: %+v %v", observed, err)
			}
			reportData, err := os.ReadFile(filepath.Join(root, "work", "report.json"))
			if err != nil {
				t.Fatal(err)
			}
			var report linuxEgressFixtureReport
			if err = json.Unmarshal(reportData, &report); err != nil {
				t.Fatal(err)
			}
			expected := 403
			if strings.HasSuffix(scenario, "-allow") {
				expected = 200
			}
			if report.ProxyStatus != expected || !report.DirectDenied || !report.ProxyEnvironment || !report.RuntimeCredentialPresent {
				t.Fatalf("network report: %+v expected status %d", report, expected)
			}
			heartbeat := filepath.Join(root, "work", "heartbeat")
			before, err := os.ReadFile(heartbeat)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(150 * time.Millisecond)
			after, err := os.ReadFile(heartbeat)
			if err != nil || bytes.Equal(before, after) {
				t.Fatalf("relay-backed HTTP stopped after client exit: %v", err)
			}
			access, err := LinuxRuntimeAccess(ctx, handle)
			if err != nil {
				t.Fatal(err)
			}
			if err = filepath.WalkDir(filepath.Dir(handle.Socket), func(path string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if !entry.Type().IsRegular() {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for _, secret := range []string{"FAKE-EGRESS-ARGV-VALUE", "FAKE-EGRESS-ENV-VALUE", access.Token} {
					if bytes.Contains(data, []byte(secret)) {
						return fmt.Errorf("worker secret persisted in control file %s", path)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err = StopLinuxSupervisor(ctx, handle, 3*time.Second); err != nil {
				t.Fatal(err)
			}
			observed, err = InspectLinuxSupervisor(ctx, handle)
			if err != nil || observed.Alive || len(observed.Processes) != 0 {
				t.Fatalf("Stop did not confirm an empty tree: %+v %v", observed, err)
			}
			if _, err = os.Stat(filepath.Join(filepath.Dir(handle.Socket), "egress.sock")); !os.IsNotExist(err) {
				t.Fatalf("egress listener survived Stop: %v", err)
			}
			before, err = os.ReadFile(heartbeat)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			after, err = os.ReadFile(heartbeat)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("worker progressed after Stop: %v", err)
			}
			if err = CloseLinuxSupervisor(ctx, handle); err != nil {
				t.Fatal(err)
			}
			closed, cleaned = true, true
			if _, err = os.Stat(filepath.Join(os.Getenv("UNIMI_CGROUP_PARENT"), "unimi-"+handle.ID)); !os.IsNotExist(err) {
				t.Fatalf("empty cgroup survived Close: %v", err)
			}
			t.Logf("proxy status %d; direct TCP denied; worker+relay survived client exit; Stop confirmed populated=0", report.ProxyStatus)
		})
	}
}

func runLinuxEgressFixtureClient() error {
	root, executable := os.Getenv("UNIMI_EGRESS_FIXTURE_ROOT"), os.Getenv("UNIMI_EGRESS_FIXTURE_EXE")
	target, err := url.Parse(os.Getenv("UNIMI_EGRESS_FIXTURE_TARGET"))
	if err != nil {
		return err
	}
	scenario := os.Getenv("UNIMI_EGRESS_FIXTURE_SCENARIO")
	cfg := LinuxSupervisorConfig{HelperPath: os.Getenv("UNIMI_SUPERVISOR_PATH"), BubblewrapPath: os.Getenv("UNIMI_BWRAP_PATH"), CgroupParent: os.Getenv("UNIMI_CGROUP_PARENT"), RuntimeParent: filepath.Join(root, "control")}
	spec := role.Spec{View: role.View{ReadOnly: []string{executable}, ReadWrite: []string{filepath.Join(root, "work")}, Workdir: filepath.Join(root, "work")}, Network: role.NetSpec{Policy: "public_no_lan"}}
	expected := 403
	switch scenario {
	case "public-default-deny":
	case "public-allow":
		spec.Network.Allow = []string{target.Host}
		expected = 200
	case "unimi-deny":
		spec.Network.Policy = "unimi_only"
	case "unimi-allow":
		spec.Network.Policy = "unimi_only"
		endpoint, err := egress.ParseEndpoint(target.Host)
		if err != nil {
			return err
		}
		cfg.UnimiEndpoints = []egress.Endpoint{endpoint}
		expected = 200
	default:
		return fmt.Errorf("unknown network fixture scenario")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	handle, err := CreateLinuxSupervisor(ctx, cfg, spec)
	if handle.ID != "" {
		data, marshalErr := json.Marshal(handle)
		if marshalErr != nil {
			return marshalErr
		}
		if writeErr := os.WriteFile(filepath.Join(root, "control", "handle.json"), data, 0600); writeErr != nil {
			return writeErr
		}
	}
	if err != nil {
		return err
	}
	env := map[string]string{"UNIMI_EGRESS_FIXTURE_MODE": "worker", "UNIMI_EGRESS_FIXTURE_WORK": filepath.Join(root, "work"), "UNIMI_EGRESS_FIXTURE_TARGET": target.String(), "UNIMI_EGRESS_FIXTURE_EXPECTED": strconv.Itoa(expected), "UNIMI_EGRESS_FAKE_SECRET": "FAKE-EGRESS-ENV-VALUE", "NO_PROXY": "*", "no_proxy": "*", "HTTP_PROXY": "http://untrusted.invalid:1234"}
	if _, err = StartLinuxSupervisor(ctx, handle, []string{executable, "-test.run=^TestLinuxEgressIsolation$", "FAKE-EGRESS-ARGV-VALUE"}, env); err != nil {
		return err
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "work", "report.json")); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("worker network report missing; inspect private supervisor logs")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runLinuxEgressFixtureWorker() error {
	target, err := url.Parse(os.Getenv("UNIMI_EGRESS_FIXTURE_TARGET"))
	if err != nil {
		return fmt.Errorf("invalid fixture target")
	}
	proxy, err := url.Parse(os.Getenv("HTTP_PROXY"))
	if err != nil || proxy.Scheme != "http" || proxy.Hostname() != "127.0.0.1" {
		return fmt.Errorf("invalid injected proxy")
	}
	for _, key := range []string{"HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if os.Getenv(key) != proxy.String() {
			return fmt.Errorf("proxy environment mismatch")
		}
	}
	for _, key := range []string{"NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
		if _, present := os.LookupEnv(key); present {
			return fmt.Errorf("proxy bypass environment survived")
		}
	}
	expected, err := strconv.Atoi(os.Getenv("UNIMI_EGRESS_FIXTURE_EXPECTED"))
	if err != nil {
		return err
	}
	conn, directErr := net.DialTimeout("tcp", target.Host, time.Second)
	if directErr == nil {
		conn.Close()
		return fmt.Errorf("direct host TCP unexpectedly reachable")
	}
	if os.Getenv("UNIMI_EGRESS_FAKE_SECRET") != "FAKE-EGRESS-ENV-VALUE" || len(os.Args) < 2 || os.Args[len(os.Args)-1] != "FAKE-EGRESS-ARGV-VALUE" {
		return fmt.Errorf("anonymous worker command payload changed")
	}
	report := linuxEgressFixtureReport{DirectDenied: true, ProxyEnvironment: true, RuntimeCredentialPresent: len(os.Getenv(linuxRuntimeTokenEnv)) == 64}
	transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	work := os.Getenv("UNIMI_EGRESS_FIXTURE_WORK")
	for count := 1; ; count++ {
		response, err := client.Get(target.String())
		if err != nil {
			return fmt.Errorf("fixture proxy request failed")
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != expected || expected == 200 && string(body) != "egress-ok" {
			return fmt.Errorf("fixture proxy response mismatch: status %d", response.StatusCode)
		}
		report.ProxyStatus = response.StatusCode
		if err = os.WriteFile(filepath.Join(work, "heartbeat"), []byte(strconv.Itoa(count)), 0600); err != nil {
			return err
		}
		if count == 1 {
			data, err := json.Marshal(report)
			if err != nil {
				return err
			}
			if err = os.WriteFile(filepath.Join(work, "report.json"), data, 0600); err != nil {
				return err
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
}
