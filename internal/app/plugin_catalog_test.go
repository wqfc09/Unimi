package app

import (
	"testing"

	"github.com/wqfc09/unimi/core/contract/op"
)

func TestPluginCatalogDefinitionIsReadOnlyAndSearchable(t *testing.T) {
	def := pluginCatalogDefinition(nil)
	if def.Name != "plugin.catalog" || def.Risk != op.RiskRead || def.Mode != op.ModeSync || def.Visibility != op.VisSearch {
		t.Fatalf("unexpected plugin catalog definition: %+v", def)
	}
}

func TestPluginCompositionDefinitionIsReadOnlyAndSearchable(t *testing.T) {
	def := pluginCompositionDefinition(nil)
	if def.Name != "plugin.composition" || def.Risk != op.RiskRead || def.Mode != op.ModeSync || def.Visibility != op.VisSearch {
		t.Fatalf("unexpected plugin composition definition: %+v", def)
	}
}
