package ui

import (
	"os"
	"testing"
)

func TestParseColor(t *testing.T) {
	cases := map[string]ColorMode{
		"auto":     ColorAuto,
		"always":   ColorAlways,
		"never":    ColorNever,
		" ALWAYS ": ColorAlways,
		"bogus":    ColorAuto,
		"":         ColorAuto,
	}
	for value, want := range cases {
		if got := ParseColor(value); got != want {
			t.Errorf("ParseColor(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestEnabledExplicitModes(t *testing.T) {
	if Enabled(ColorNever, os.Stdout) {
		t.Error("ColorNever enabled color")
	}
	if !Enabled(ColorAlways, os.Stdout) {
		t.Error("ColorAlways disabled color")
	}
}

func TestEnabledAutoRejectsNonTerminal(t *testing.T) {
	if Enabled(ColorAuto, os.Stdout) {
		t.Error("ColorAuto enabled color for a non-terminal")
	}
}

func TestPaint(t *testing.T) {
	if got := Paint(false, Red, "x"); got != "x" {
		t.Fatalf("Paint(disabled) = %q, want %q", got, "x")
	}
	if got := Paint(true, Red, "x"); got != Red+"x"+Reset {
		t.Fatalf("Paint(enabled) = %q, want %q", got, Red+"x"+Reset)
	}
	if got := Paint(true, Red, ""); got != "" {
		t.Fatalf("Paint(empty) = %q, want empty", got)
	}
}

func TestInteractiveRejectsNonTerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if Interactive(f) {
		t.Error("Interactive enabled a non-terminal")
	}
}
