package restic

import "testing"

func TestResticChunkerCanonicalIncludesAllBoundaryParameters(t *testing.T) {
	base := resticChunkerConfig{Polynomial: "b sce", MinSize: 5 << 20, MaxSize: 8 << 20}
	got, err := base.canonical()
	if err != nil || got != "b sce:5242880:8388608" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	changedMin := base
	changedMin.MinSize++
	other, err := changedMin.canonical()
	if err != nil || other == got {
		t.Fatalf("changed min size was not distinguished: %q", other)
	}
	changedMax := base
	changedMax.MaxSize++
	other, err = changedMax.canonical()
	if err != nil || other == got {
		t.Fatalf("changed max size was not distinguished: %q", other)
	}
}

func TestResticChunkerCanonicalRejectsIncompleteConfig(t *testing.T) {
	for _, cfg := range []resticChunkerConfig{
		{},
		{Polynomial: "p", MinSize: 0, MaxSize: 1},
		{Polynomial: "p", MinSize: 2, MaxSize: 0},
		{Polynomial: "p", MinSize: 2, MaxSize: 1},
	} {
		if _, err := cfg.canonical(); err == nil {
			t.Fatalf("accepted invalid chunker config: %+v", cfg)
		}
	}
}

func TestResticChunkerCanonicalAcceptsDefaultBounds(t *testing.T) {
	got, err := (resticChunkerConfig{Polynomial: "p"}).canonical()
	if err != nil || got != "p:default" {
		t.Fatalf("restic default bounds: got=%q err=%v", got, err)
	}
}
