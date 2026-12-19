package restic

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

type testSecrets map[string][]byte

func (s testSecrets) Get(_ context.Context, ref string) ([]byte, error) {
	return append([]byte(nil), s[ref]...), nil
}

type testWork struct {
	intents     []string
	outcomes    []error
	failOutcome bool
}

func (*testWork) ID() ids.WorkID               { return "w_restic_test" }
func (*testWork) Stage(string, *host.Progress) {}
func (w *testWork) Intent(kind string, _ any) (host.AttemptID, error) {
	w.intents = append(w.intents, kind)
	return host.AttemptID(kind), nil
}
func (w *testWork) Outcome(_ host.AttemptID, _ any, err error) error {
	w.outcomes = append(w.outcomes, err)
	if w.failOutcome {
		return errs.New(errs.Unavailable, "test_persist_failure", "测试持久化失败")
	}
	return nil
}
func (*testWork) Cancelled() <-chan struct{} { return nil }

func realBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("UNIMI_RESTIC_BINARY")
	if binary == "" {
		t.Skip("设置 UNIMI_RESTIC_BINARY 为明确下载或安装的 restic 绝对路径以运行真实仓库集成测试")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UNIMI_RESTIC_BINARY 必须为绝对路径")
	}
	return binary
}

func TestRealStoreLifecycleAndRecovery(t *testing.T) {
	binary := realBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	root := t.TempDir()
	password := make([]byte, 32)
	if _, err := rand.Read(password); err != nil {
		t.Fatal(err)
	}
	// 使用内存中生成的单行密码，既不读取用户秘密，也不写普通文件。
	password = []byte(strings.Map(func(r rune) rune { return 'a' + r%26 }, string(password)))
	secrets := testSecrets{"secret://restic/test": password}
	newStore := func(location string) *Store {
		s, err := New(Config{Binary: binary, Location: location, Access: "direct", Repositories: map[string]Repository{"ws_test": {Path: filepath.Join(root, location), PasswordRef: "secret://restic/test"}}}, secrets)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := newStore("a"), newStore("b")
	versionOutput, err := a.run(ctx, "ws_test", nil, "", false, "version")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Init(ctx, "ws_test", nil, &testWork{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Init(ctx, "ws_test", a, &testWork{}); err != nil {
		t.Fatal(err)
	}
	left, err := a.chunker(ctx, "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	right, err := b.chunker(ctx, "ws_test")
	if err != nil || left != right {
		t.Fatalf("分块参数不一致: %v", err)
	}
	// 继承的 restic 与云端凭据不应影响子进程。
	t.Setenv("RESTIC_PASSWORD", "inherited-invalid-value")
	t.Setenv("RESTIC_REPOSITORY", "/nonexistent/inherited-repo")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "inherited-value")
	src := filepath.Join(root, "source")
	if err := os.MkdirAll(filepath.Join(src, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "hello.txt"), []byte("hello restic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	meta := snapshot.SnapMeta{Workspace: "ws_test", Snapshot: "S-0001", Kind: "git"}
	w := &testWork{}
	created, err := a.Push(ctx, "ws_test", src, meta, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.intents) != 1 || len(w.outcomes) != 1 || w.outcomes[0] != nil {
		t.Fatal("未完整记录备份意图与结果")
	}
	list, err := a.List(ctx, "ws_test")
	if err != nil || len(list) != 1 || list[0].NativeID != created.NativeID {
		t.Fatalf("列举错误: %v %+v", err, list)
	}
	r, info, err := a.ReadFile(ctx, "ws_test", "S-0001", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	closeErr := r.Close()
	if err != nil || closeErr != nil || string(data) != "hello restic\n" || info.Size != int64(len(data)) {
		t.Fatalf("dump 内容错误: %q %v %v %+v", data, err, closeErr, info)
	}
	if _, _, err := a.ReadFile(ctx, "ws_test", "S-0001", "missing"); errs.Normalize(err).Code != errs.NotFound {
		t.Fatalf("不存在文件: %v", err)
	}
	copied, err := b.CopyFrom(ctx, "ws_test", "S-0001", a, &testWork{})
	if err != nil {
		t.Fatal(err)
	}
	verify, err := b.Verify(ctx, "ws_test", "S-0001")
	if err != nil || !verify.OK {
		t.Fatalf("check: %+v %v", verify, err)
	}
	dst := filepath.Join(root, "restored")
	if err := b.Restore(ctx, "ws_test", "S-0001", dst, &testWork{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hello.txt", ".git/HEAD"} {
		before, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(before) != string(after) {
			t.Fatalf("restore %s: %v", name, err)
		}
	}
	// 外部成功后回执持久化失败：新实例只依赖仓库标签恢复真实结果。
	meta.Snapshot = "S-0002"
	_, err = a.Push(ctx, "ws_test", src, meta, &testWork{failOutcome: true})
	if errs.Normalize(err).Code != errs.UnknownOutcome {
		t.Fatalf("丢失回执未报告未知: %v", err)
	}
	restarted := newStore("a")
	recovered, err := restarted.Observe(ctx, "ws_test", "S-0002")
	if err != nil {
		t.Fatal(err)
	}
	// 即使原生快照可见，缺少退出成功后写入的标记也必须保持未知。
	if _, err := a.run(ctx, "ws_test", nil, src, true, "backup", "--quiet", "--tag", "workspace=ws_test", "--tag", "unimi=S-0004", "."); err != nil {
		t.Fatal(err)
	}
	_, unmarkedErr := restarted.Observe(ctx, "ws_test", "S-0004")
	if errs.Normalize(unmarkedErr).Code != errs.UnknownOutcome {
		t.Fatalf("未确认快照被当成成功: %v", unmarkedErr)
	}
	// 真正启动 backup 后杀掉进程；未完成标签不能作为成功证据。
	large := make([]byte, 32<<20)
	if _, err := rand.Read(large); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "large.txt"), large, 0600); err != nil {
		t.Fatal(err)
	}
	clear(large)
	cmd, cleanup, err := a.command(ctx, "ws_test", nil, src, "backup", "--quiet", "--tag", "workspace=ws_test", "--tag", "unimi=S-0003", ".")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cleanup()
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	lockSeen := false
	for time.Now().Before(deadline) {
		locks, readErr := os.ReadDir(filepath.Join(root, "a", "locks"))
		if readErr == nil && len(locks) > 0 {
			lockSeen = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	cleanup()
	if !lockSeen || killErr != nil || waitErr == nil {
		t.Fatalf("未完成真实中断: lock=%v kill=%v wait=%v", lockSeen, killErr, waitErr)
	}
	_, observeErr := restarted.Observe(ctx, "ws_test", "S-0003")
	observeCode := errs.Normalize(observeErr).Code
	if observeCode != errs.NotFound && observeCode != errs.UnknownOutcome {
		t.Fatalf("中断对账错误: %v", observeErr)
	}
	if err := b.Forget(ctx, "ws_test", "S-0001"); err != nil {
		t.Fatal(err)
	}
	remaining, err := b.List(ctx, "ws_test")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("forget: %v %+v", err, remaining)
	}
	packs, err := os.ReadDir(filepath.Join(root, "b", "data"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("forget 意外清理数据包: %v", err)
	}
	evidence := map[string]any{"restic_version": strings.TrimSpace(string(versionOutput)), "repositories": 2, "workspace": "ws_test", "snapshot": created, "copied": copied, "recovered_after_lost_receipt": recovered, "chunker_parameters_equal": left == right, "read_file": "hello restic\n", "git_head_restored": true, "full_data_check": verify, "kill_after_repository_lock": lockSeen, "killed_backup_observation": observeCode, "unmarked_snapshot_observation": errs.Normalize(unmarkedErr).Code, "forget_kept_data_packs": true, "inherited_credentials_cleared": true, "test_data_cleaned_by": "testing.T.TempDir cleanup"}
	encoded, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(encoded))
	if output := os.Getenv("UNIMI_RESTIC_EVIDENCE"); output != "" {
		if err := os.WriteFile(output, append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigurationAndBoundaryErrors(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Binary: binary, Location: "local", Access: "direct", Repositories: map[string]Repository{"ws_test": {Path: t.TempDir(), PasswordRef: "secret://restic/test"}}}
	s, err := New(config, testSecrets{"secret://restic/test": []byte("test-only")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Push(context.Background(), "ws_test", ".", snapshot.SnapMeta{}, nil); errs.Normalize(err).Reason != "work_required" {
		t.Fatal(err)
	}
	if _, _, err := s.ReadFile(context.Background(), "ws_test", "S-0001", "../secret"); errs.Normalize(err).Code != errs.InvalidInput {
		t.Fatal(err)
	}
	config.Access = "restore"
	restore, err := New(config, testSecrets{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := restore.ReadFile(context.Background(), "ws_test", "S-0001", "hello.txt"); errs.Normalize(err).Code != errs.Unavailable {
		t.Fatal(err)
	}
	cmd, cleanup, err := s.command(context.Background(), "ws_test", nil, "", "snapshots")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, e := range cmd.Env {
		if strings.HasPrefix(e, "RESTIC_") || strings.HasPrefix(e, "AWS_") {
			t.Fatalf("凭据环境继承: %q", e)
		}
	}
	if strings.Contains(strings.Join(cmd.Args, " "), "test-only") {
		t.Fatal("密码进入 argv")
	}
	config.PluginID = "restic-local"
	custom, err := New(config, testSecrets{})
	if err != nil || custom.Manifest().ID != "restic-local" {
		t.Fatalf("独立插件身份: %v", err)
	}
	config.PluginID = "restic--bad"
	if _, err := New(config, testSecrets{}); errs.Normalize(err).Reason != "invalid_plugin_id" {
		t.Fatalf("非法插件身份: %v", err)
	}
}

func TestRepositoryDirectoryAliases(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	actual, alias := filepath.Join(root, "Actual"), filepath.Join(root, "alias")
	if err := os.Mkdir(actual, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, alias); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "new/nested-repository"} {
		config := Config{Binary: binary, Location: "local", Access: "direct", Repositories: map[string]Repository{
			"ws_first":  {Path: filepath.Join(actual, suffix), PasswordRef: "secret://restic/test"},
			"ws_second": {Path: filepath.Join(alias, suffix), PasswordRef: "secret://restic/test"},
		}}
		if _, err := New(config, nil); errs.Normalize(err).Reason != "shared_repository" {
			t.Fatalf("别名复用未被拒绝 (%q): %v", suffix, err)
		}
	}
	config := Config{Binary: binary, Location: "local", Access: "direct", Repositories: map[string]Repository{
		"ws_first":  {Path: filepath.Join(actual, "new/first"), PasswordRef: "secret://restic/test"},
		"ws_second": {Path: filepath.Join(alias, "new/second"), PasswordRef: "secret://restic/test"},
	}}
	if _, err := New(config, nil); err != nil {
		t.Fatalf("不同新仓库无法构造: %v", err)
	}
	caseAlias := filepath.Join(root, "actual")
	if info, err := os.Stat(caseAlias); err == nil {
		actualInfo, err := os.Stat(actual)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(info, actualInfo) {
			config.Repositories["ws_first"] = Repository{Path: actual, PasswordRef: "secret://restic/test"}
			config.Repositories["ws_second"] = Repository{Path: caseAlias, PasswordRef: "secret://restic/test"}
			if _, err := New(config, nil); errs.Normalize(err).Reason != "shared_repository" {
				t.Fatalf("大小写别名未被拒绝: %v", err)
			}
		}
	}
}

func TestRemoteRepositoryRequiresAccessDeclaration(t *testing.T) {
	binary := realBinary(t)
	secrets := testSecrets{"secret://restic/test": []byte("fixture-password")}
	_, err := New(Config{Binary: binary, Location: "remote", Access: "direct", Repositories: map[string]Repository{"ws_remote": {Path: "rclone:gdrive:unimi/ws_remote", PasswordRef: "secret://restic/test"}}}, secrets)
	if err == nil || errs.Normalize(err).Reason != "remote_repository_access_required" {
		t.Fatalf("remote repository without access accepted: %v", err)
	}
}

func TestRemoteRouteDiagnostics(t *testing.T) {
	if err := SelectRemoteRoute(RouteDirect); err != nil {
		t.Fatal(err)
	}
	for _, route := range []RemoteRoute{RouteTailscale, RouteCFTunnel} {
		if err := SelectRemoteRoute(route); err == nil || errs.Normalize(err).Reason != "remote_route_unavailable" {
			t.Fatalf("route %q: %v", route, err)
		}
	}
}

func TestTrustedNodeOAuthAdapterAndEphemeralConfig(t *testing.T) {
	secrets := testSecrets{"secret://oauth/refresh": []byte("fixture-refresh")}
	auditor := testOAuthAuditor{}
	adapter := TrustedNodeOAuthAdapter{Secrets: secrets, Audit: &auditor, Config: OAuthProviderConfig{Issuer: "https://issuer-a", ClientID: "client-a", Scopes: []string{"restic.read"}, Audience: "restic", RefreshRef: "secret://oauth/refresh", Node: "node_trusted", Principal: "prn_owner"}, ExchangeProvider: tokenExchangeFunc(func(_ context.Context, cfg OAuthProviderConfig, token []byte) (time.Time, error) {
		if cfg.Issuer != "https://issuer-a" || cfg.Audience != "restic" {
			t.Fatalf("oauth binding missing: %+v", cfg)
		}
		if string(token) != "fixture-refresh" {
			t.Fatalf("unexpected fixture token")
		}
		return time.Unix(123, 0), nil
	})}
	access, err := adapter.Exchange(context.Background(), "secret://oauth/refresh")
	if err != nil || access.ExpiresAt != 123 {
		t.Fatalf("exchange: %+v %v", access, err)
	}
	if len(auditor.events) != 1 || auditor.events[0].Ref != "secret://oauth/refresh" || auditor.events[0].Node != "node_trusted" || auditor.events[0].Principal != "prn_owner" {
		t.Fatalf("missing metadata-only audit: %+v", auditor.events)
	}
	path, cleanup, err := PrepareEphemeralConfig(t.TempDir(), []byte("[gdrive]\ntoken=fixture\n"))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config permissions: %v %v", info, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("ephemeral config remained: %v", err)
	}
}

func TestOAuthDiscoveryValidationAndAuditRequired(t *testing.T) {
	if err := ValidateOAuthDiscovery(OAuthDiscovery{Issuer: "https://issuer", AuthorizationEndpoint: "https://issuer/auth", TokenEndpoint: "https://issuer/token"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOAuthDiscovery(OAuthDiscovery{Issuer: "https://issuer"}); err == nil {
		t.Fatal("incomplete discovery accepted")
	}
	adapter := TrustedNodeOAuthAdapter{Secrets: testSecrets{"secret://oauth/refresh": []byte("x")}, Config: OAuthProviderConfig{Issuer: "https://issuer", ClientID: "client", Audience: "aud", Scopes: []string{"read"}, RefreshRef: "secret://oauth/refresh", Node: "node_trusted", Principal: "prn_owner"}, ExchangeProvider: tokenExchangeFunc(func(context.Context, OAuthProviderConfig, []byte) (time.Time, error) { return time.Now(), nil })}
	if _, err := adapter.Exchange(context.Background(), "secret://oauth/refresh"); err == nil || errs.Normalize(err).Reason != "oauth_audit_unavailable" {
		t.Fatalf("missing audit not rejected: %v", err)
	}
}

func TestEphemeralConfigRejectsExpiredAccess(t *testing.T) {
	now := time.Unix(100, 0)
	if _, _, err := PrepareEphemeralConfigUntil(t.TempDir(), []byte("token"), now, now); err == nil || errs.Normalize(err).Reason != "oauth_access_expired" {
		t.Fatalf("expired access accepted: %v", err)
	}
	path, cleanup, err := PrepareEphemeralConfigUntil(t.TempDir(), []byte("token"), now.Add(time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("ephemeral access remained: %v", err)
	}
}

type testOAuthAuditor struct{ events []SecretAccessEvent }

func (a *testOAuthAuditor) RecordSecretAccess(_ context.Context, event SecretAccessEvent) error {
	a.events = append(a.events, event)
	return nil
}

type tokenExchangeFunc func(context.Context, OAuthProviderConfig, []byte) (time.Time, error)

func (f tokenExchangeFunc) Exchange(ctx context.Context, cfg OAuthProviderConfig, token []byte) (time.Time, error) {
	return f(ctx, cfg, token)
}
