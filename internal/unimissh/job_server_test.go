//go:build !windows

package unimissh

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestJobTimeoutAndRetention(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var s jobServer
	s.init(ctx, ServerConfig{Root: t.TempDir(), WorkTimeout: 250 * time.Millisecond})
	defer s.Wait()
	defer cancel()
	r := jobRequest{Action: "start", Token: strings.Repeat("a", 64), Command: "printf ok; sleep 10 & wait"}
	j, problem := s.handle(r)
	if problem != "" {
		t.Fatal(problem)
	}
	if _, problem := s.handle(r); problem != "duplicate" {
		t.Fatalf("duplicate start: %q", problem)
	}
	deadline := time.After(3 * time.Second)
	for {
		j.mu.Lock()
		done, changed := j.result != nil, j.changed
		j.mu.Unlock()
		if done {
			break
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatal("timeout did not stop the process group")
		}
	}
	r.Action, r.Command = "attach", ""
	if found, problem := s.handle(r); found != j || problem != "" || j.result.ExitCode != 124 || j.result.Stdout != "ok" {
		t.Fatalf("timeout: %+v, %q", j.result, problem)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if left := time.Until(j.expires); left < 29*time.Minute || left > 30*time.Minute {
		t.Fatalf("retention: %s", left)
	}
	s.prune(j.expires.Add(-time.Nanosecond))
	if s.jobs[r.Token] != j || s.running != 0 || s.used != 4 {
		t.Fatalf("retained jobs %d running %d bytes %d", len(s.jobs), s.running, s.used)
	}
	s.prune(j.expires)
	if len(s.jobs) != 0 || s.used != 0 {
		t.Fatalf("expired jobs %d bytes %d", len(s.jobs), s.used)
	}
}

func TestJobShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var s jobServer
	s.init(ctx, ServerConfig{Root: t.TempDir(), WorkTimeout: DefaultWorkTimeout})
	j, problem := s.handle(jobRequest{Action: "start", Token: strings.Repeat("b", 64), Command: "sleep 10"})
	cancel()
	s.Wait()
	if problem != "" || j.result.ExitCode != 137 {
		t.Fatalf("shutdown: %q, job %+v", problem, j)
	}
}
