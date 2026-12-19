package app

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"testing"

	"github.com/wqfc09/unimi/core/contract/op"
)

// 固定只读资料用于十题答案核验，不调用模型或外部数据服务。
func TestMCPEvaluationReadOnlyFixture(t *testing.T) {
	f := setupMCP(t)
	files := map[string]string{
		"manifest.json":  `{"cases":"cases.json","reviews":"reviews.json","schedule":"schedule.json","inventory":"inventory.json","fixture_date":"2026-01-15"}`,
		"cases.json":     `[{"id":"case-a","name":"Anterior guide","revision":3,"status":"ready","minutes":40},{"id":"case-b","name":"Apical revision","revision":4,"status":"ready","minutes":60},{"id":"case-c","name":"Posterior guide","revision":2,"status":"ready","minutes":25}]`,
		"reviews.json":   `[{"case":"case-a","approved":true,"reviewer":"Lin","findings":0},{"case":"case-b","approved":false,"reviewer":"Zhou","findings":2},{"case":"case-c","approved":true,"reviewer":"Wang","findings":0}]`,
		"schedule.json":  `[{"case":"case-a","time":"09:00","room":"A1"},{"case":"case-b","time":"10:00","room":"B1"},{"case":"case-c","time":"11:00","room":"A1"}]`,
		"inventory.json": `{"stock":10,"reservations":{"case-a":2,"case-b":3,"case-c":1}}`,
	}
	for name, content := range files {
		if err := os.WriteFile(f.workspace+"/alpha/"+name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	key := f.issue(t, "read-only-evaluation", "read_only", "ws_alpha", op.RiskRead)
	session := f.connect(t, key.Key, "2026-07-28")
	read := func(name string, into any) {
		t.Helper()
		result := requireMCPResult(t, mcpCall(t, session, "fs.read", map[string]any{"path": "unimi://mcp/alpha/" + name}))
		if err := json.Unmarshal([]byte(result.Data.(map[string]any)["content"].(string)), into); err != nil {
			t.Fatal(err)
		}
	}
	var manifest map[string]string
	read("manifest.json", &manifest)
	type caseRow struct {
		ID, Name, Status  string
		Revision, Minutes int
	}
	type reviewRow struct {
		Case, Reviewer string
		Approved       bool
		Findings       int
	}
	type scheduleRow struct{ Case, Time, Room string }
	var cases []caseRow
	var reviews []reviewRow
	var schedule []scheduleRow
	var inventory struct {
		Stock        int
		Reservations map[string]int
	}
	read(manifest["cases"], &cases)
	read(manifest["reviews"], &reviews)
	read(manifest["schedule"], &schedule)
	read(manifest["inventory"], &inventory)
	byCase := map[string]caseRow{}
	byReview := map[string]reviewRow{}
	for _, row := range cases {
		byCase[row.ID] = row
	}
	for _, row := range reviews {
		byReview[row.Case] = row
	}
	sort.Slice(schedule, func(i, j int) bool { return schedule[i].Time < schedule[j].Time })
	shortest, blocked, maxReserved := "", "", ""
	shortestMinutes := int(^uint(0) >> 1)
	approvedMinutes, remaining := 0, inventory.Stock
	firstReviewer, blockedTime, latestApproved := "", "", ""
	roomMinutes := map[string]int{}
	largestReservation, bFindings := 0, 0
	for _, row := range cases {
		review := byReview[row.ID]
		if row.Status == "ready" && review.Approved {
			approvedMinutes += row.Minutes
			remaining -= inventory.Reservations[row.ID]
			if row.Minutes < shortestMinutes {
				shortestMinutes = row.Minutes
				shortest = row.Name
			}
		}
		if row.Status == "ready" && !review.Approved {
			blocked = row.Name
		}
		if inventory.Reservations[row.ID] > largestReservation {
			largestReservation = inventory.Reservations[row.ID]
			maxReserved = row.Name
		}
	}
	for _, slot := range schedule {
		row, review := byCase[slot.Case], byReview[slot.Case]
		roomMinutes[slot.Room] += row.Minutes
		if row.Status == "ready" && review.Approved {
			if firstReviewer == "" {
				firstReviewer = review.Reviewer
			}
			latestApproved = strconv.Itoa(row.Revision)
		}
		if !review.Approved {
			blockedTime = slot.Time
		}
		if slot.Room == "B1" {
			bFindings += review.Findings
		}
	}
	largestRoom := ""
	largestRoomMinutes := -1
	for room, minutes := range roomMinutes {
		if minutes > largestRoomMinutes {
			largestRoom, largestRoomMinutes = room, minutes
		}
	}
	answers := []string{shortest, blocked, firstReviewer, strconv.Itoa(approvedMinutes), blockedTime, largestRoom, maxReserved, strconv.Itoa(remaining), latestApproved, strconv.Itoa(bFindings)}
	expected := []string{"Posterior guide", "Apical revision", "Lin", "65", "10:00", "A1", "Apical revision", "7", "2", "2"}
	for i, answer := range answers {
		if answer != expected[i] {
			t.Errorf("evaluation %d: got %q want %q", i+1, answer, expected[i])
		}
	}
}
