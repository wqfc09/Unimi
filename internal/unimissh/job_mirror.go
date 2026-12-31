package unimissh

import (
	"slices"
	"strings"
)

// JobMirror 依附于原尝试令牌，随执行端内存回执过期。摘要只用于比对，不授予执行权。
type JobMirror struct {
	Version    int64    `json:"version"`
	State      string   `json:"state"`
	PlanDigest string   `json:"plan_digest"`
	Steps      int      `json:"steps"`
	Receipts   []string `json:"receipts"`
	Uncertain  bool     `json:"uncertain"`
}

func validDigest(s string) bool { return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == "" }

// 每批最多 12 步。同一版本可增加已确认的回执，禁止改写已确认前缀。
func (next *JobMirror) accepts(previous *JobMirror) bool {
	if next == nil || next.Version < 1 || !validDigest(next.PlanDigest) || next.Steps < 1 || next.Steps > 12 || len(next.Receipts) > next.Steps {
		return false
	}
	switch next.State {
	case "running", "unknown", "cancel_requested", "preparing", "cancelled", "failed", "succeeded":
	default:
		return false
	}
	for _, digest := range next.Receipts {
		if !validDigest(digest) {
			return false
		}
	}
	if previous == nil {
		return true
	}
	n := len(previous.Receipts)
	if next.Version < previous.Version || next.PlanDigest != previous.PlanDigest || next.Steps != previous.Steps || len(next.Receipts) < n || !slices.Equal(next.Receipts[:n], previous.Receipts) {
		return false
	}
	if next.Version == previous.Version && (next.State != previous.State || !previous.Uncertain && next.Uncertain && len(next.Receipts) == n) {
		return false
	}
	return true
}
