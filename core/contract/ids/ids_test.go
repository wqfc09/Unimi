package ids_test

import (
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

func TestParseAllPrefixes(t *testing.T) {
	cases := []struct {
		input string
		kind  ids.Kind
	}{
		{"node_mac", ids.KindNode},
		{"op_01JC8Z4K000000000000000000", ids.KindOp},
		{"w_01JC8Z4K000000000000000000", ids.KindWork},
		{"ev_01JC8Z4K000000000000000000", ids.KindEvent},
		{"m_01JC8Z4K000000000000000000", ids.KindMessage},
		{"ws_myapp", ids.KindWorkspace},
		{"prn_01JC8Z4K000000000000000000", ids.KindPrincipal},
		{"cli_01JC8Z4K000000000000000000", ids.KindClient},
		{"ses_01JC8Z4K000000000000000000", ids.KindSession},
		{"apr_01JC8Z4K000000000000000000", ids.KindApproval},
		{"rev_01JC8Z4K000000000000000000", ids.KindReview},
		{"agt_myapp_claude", ids.KindAgent},
		{"thr_01JC8Z4K000000000000000000", ids.KindThread},
		{"trn_01JC8Z4K000000000000000000", ids.KindTurn},
		{"pl_01JC8Z4K000000000000000000", ids.KindPlan},
		{"n_01JC8Z4K000000000000000000", ids.KindNote},
		{"ls_01JC8Z4K000000000000000000", ids.KindLease},
		{"spk_01JC8Z4K000000000000000000", ids.KindSessionPack},
		{"msg_01JC8Z4K000000000000000000", ids.KindInboxMessage},
		{"pk_01JC8Z4K000000000000000000", ids.KindPasskey},
		{"cand_01JC8Z4K000000000000000000", ids.KindCandidate},
		{"att_01JC8Z4K000000000000000000", ids.KindAttempt},
		{"S-0042", ids.KindSnapshot},
		{"S-Node1-0043+T1", ids.KindSnapshot},
		{"unimi://PC/myapp/src/a.go", ids.KindAddress},
		{"git:3fa9c2e", ids.KindExternal},
		{"restic:a1b2c3d4", ids.KindExternal},
		{"codex:thread_abc", ids.KindExternal},
		{"claude:sess_xyz", ids.KindExternal},
	}
	for _, tt := range cases {
		t.Run(tt.input, func(t *testing.T) {
			kind, value, err := ids.Parse(tt.input)
			if err != nil || kind != tt.kind || value == "" {
				t.Fatalf("Parse = %q %q %v", kind, value, err)
			}
		})
	}
	for _, input := range []string{"", "unknown_01JC8Z4K000000000000000000", "node_", "node_Mac", "ws_has-hyphen", "op_short", "op_81JC8Z4K000000000000000000", "S-42", "S-Node1-0043", "S-0043+T1", "S-Node1-0043+T0", "git:", "unimi://PC/", "unimi://bad_node/myapp", "unimi://PC/myapp?x=1"} {
		t.Run(input, func(t *testing.T) {
			_, _, err := ids.Parse(input)
			if e, ok := err.(*errs.Error); !ok || e.Code != errs.InvalidInput {
				t.Fatalf("无效标识未报 invalid_input：%v", err)
			}
		})
	}
}
func TestGeneratedIDs(t *testing.T) {
	generators := []func() string{
		func() string { return string(ids.NewOp()) },
		func() string { return string(ids.NewWork()) },
		func() string { return string(ids.NewEvent()) },
		func() string { return string(ids.NewMessage()) },
		func() string { return string(ids.NewPrincipal()) },
		func() string { return string(ids.NewClient()) },
		func() string { return string(ids.NewSession()) },
		func() string { return string(ids.NewApproval()) },
		func() string { return string(ids.NewReview()) },
		func() string { return string(ids.NewThread()) },
		func() string { return string(ids.NewTurn()) },
		func() string { return string(ids.NewPlan()) },
		func() string { return string(ids.NewNote()) },
		func() string { return string(ids.NewLease()) },
		func() string { return string(ids.NewSessionPack()) },
		func() string { return string(ids.NewInboxMessage()) },
		func() string { return string(ids.NewPasskey()) },
		func() string { return string(ids.NewCandidate()) },
		func() string { return string(ids.NewAttempt()) },
	}
	seen := map[string]bool{}
	for _, generate := range generators {
		for range 10 {
			id := generate()
			if seen[id] {
				t.Fatalf("重复标识：%s", id)
			}
			seen[id] = true
			if _, _, err := ids.Parse(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	id := ids.NewOp()
	if id.Short() != "op_"+string(id)[len(id)-6:] {
		t.Fatalf("展示标识不符：%s", id.Short())
	}
}
