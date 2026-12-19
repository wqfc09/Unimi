package app

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/wqfc09/unimi/core/contract/errs"
)

func agentProviderParameterFixture(plugin string) map[string]any {
	if plugin == "sandbox" {
		return map[string]any{"helper_path": "/uninstalled/unimi-sandbox", "bubblewrap_path": "/uninstalled/bwrap", "cgroup_parent": "/sys/fs/cgroup/unimi", "memory_bytes": int64(268435456), "processes": 64}
	}
	return map[string]any{"package_root": "/uninstalled/agent-packages", "version": "pi-1.0_2"}
}

func TestAgentProviderParametersAreTypedWithoutOpeningPaths(t *testing.T) {
	parameters, err := parsePluginParameters(map[string]json.RawMessage{
		"sandbox":   marshalPluginParameters(t, agentProviderParameterFixture("sandbox")),
		"agent-env": marshalPluginParameters(t, agentProviderParameterFixture("agent-env")),
		"agent":     json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if parameters.sandbox == nil || parameters.sandbox.HelperPath != "/uninstalled/unimi-sandbox" || parameters.sandbox.BubblewrapPath != "/uninstalled/bwrap" || parameters.sandbox.CgroupParent != "/sys/fs/cgroup/unimi" || parameters.sandbox.Limits.MemoryBytes != 268435456 || parameters.sandbox.Limits.Processes != 64 || parameters.sandbox.Limits.CPUSeconds != 0 {
		t.Fatalf("sandbox typed parameters: %+v", parameters.sandbox)
	}
	if parameters.agentEnv == nil || parameters.agentEnv.PackageRoot != "/uninstalled/agent-packages" || parameters.agentEnv.Version != "pi-1.0_2" {
		t.Fatalf("agent environment typed parameters: %+v", parameters.agentEnv)
	}
}

func TestAgentProviderParametersRejectUnknownMissingAndInvalidValues(t *testing.T) {
	for _, test := range []struct {
		plugin, field string
		value         any
		missing       bool
		reason        string
	}{
		{"sandbox", "cpu_seconds", 1, false, "unknown_plugin_parameter"},
		{"agent-env", "model", "other-model", false, "unknown_plugin_parameter"},
		{"agent", "identity", "self-reported", false, "unknown_plugin_parameter"},
		{"sandbox", "helper_path", nil, true, "plugin_parameter_required"},
		{"sandbox", "bubblewrap_path", nil, true, "plugin_parameter_required"},
		{"sandbox", "cgroup_parent", nil, true, "plugin_parameter_required"},
		{"sandbox", "memory_bytes", nil, true, "plugin_parameter_required"},
		{"sandbox", "processes", nil, true, "plugin_parameter_required"},
		{"agent-env", "package_root", nil, true, "plugin_parameter_required"},
		{"agent-env", "version", nil, true, "plugin_parameter_required"},
		{"sandbox", "helper_path", "relative/helper", false, "plugin_parameter_invalid"},
		{"sandbox", "bubblewrap_path", "/usr/../bin/bwrap", false, "plugin_parameter_invalid"},
		{"sandbox", "cgroup_parent", "/sys/fs/cgroup/unimi/", false, "plugin_parameter_invalid"},
		{"agent-env", "package_root", "./packages", false, "plugin_parameter_invalid"},
		{"agent-env", "version", ".", false, "plugin_parameter_invalid"},
		{"agent-env", "version", "..", false, "plugin_parameter_invalid"},
		{"agent-env", "version", "pi/version", false, "plugin_parameter_invalid"},
		{"agent-env", "version", "pi version", false, "plugin_parameter_invalid"},
	} {
		t.Run(test.plugin+"/"+test.field+"/"+test.reason+"/"+strconv.FormatBool(test.missing), func(t *testing.T) {
			fields := agentProviderParameterFixture(test.plugin)
			if test.plugin == "agent" {
				fields = map[string]any{}
			}
			if test.missing {
				delete(fields, test.field)
			} else {
				fields[test.field] = test.value
			}
			_, err := parsePluginParameters(map[string]json.RawMessage{test.plugin: marshalPluginParameters(t, fields)})
			failure := errs.Normalize(err)
			if failure == nil || failure.Reason != test.reason || failure.Details["plugin"] != test.plugin || failure.Details["field"] != "plugin."+test.plugin+"."+test.field {
				t.Fatalf("parameter error lacks exact location: %+v", failure)
			}
		})
	}
}

func TestSandboxProviderParameterIntegerBoundaries(t *testing.T) {
	for _, test := range []struct {
		field string
		value any
		valid bool
	}{
		{"memory_bytes", int64(1), true},
		{"memory_bytes", int64(math.MaxInt64), true},
		{"processes", 1, true},
		{"processes", int(math.MaxInt), true},
		{"memory_bytes", 0, false},
		{"memory_bytes", -1, false},
		{"memory_bytes", json.Number("1.5"), false},
		{"memory_bytes", json.Number("9223372036854775808"), false},
		{"memory_bytes", "1024", false},
		{"memory_bytes", nil, false},
		{"processes", 0, false},
		{"processes", -1, false},
		{"processes", json.Number("1.5"), false},
		{"processes", json.Number(strconv.FormatUint(uint64(math.MaxInt)+1, 10)), false},
		{"processes", nil, false},
	} {
		encoded := marshalPluginParameters(t, test.value)
		t.Run(test.field+"/"+string(encoded), func(t *testing.T) {
			fields := agentProviderParameterFixture("sandbox")
			fields[test.field] = test.value
			_, err := parseSandboxParameters(marshalPluginParameters(t, fields))
			if test.valid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			failure := errs.Normalize(err)
			if failure == nil || failure.Reason != "plugin_parameter_invalid" || failure.Details["field"] != "plugin.sandbox."+test.field {
				t.Fatalf("integer boundary accepted or missing location: %+v", failure)
			}
		})
	}
}
