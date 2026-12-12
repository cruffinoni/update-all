// Package ui centralizes terminal capability checks and ANSI styling so the
// progress dashboard and the final report agree on when color is safe.
package ui

import (
	"os"
	"strings"

	"golang.org/x/term"
)

// ANSI SGR sequences shared by every colorized surface.
const (
	Reset  = "\x1b[0m"
	Dim    = "\x1b[2m"
	Red    = "\x1b[31m"
	Green  = "\x1b[32m"
	Yellow = "\x1b[33m"
	Cyan   = "\x1b[36m"
)

// ColorMode selects when ANSI color is emitted.
type ColorMode int

const (
	// ColorAuto emits color only for an interactive terminal that wants it.
	ColorAuto ColorMode = iota
	// ColorAlways emits color even when stdout is redirected.
	ColorAlways
	// ColorNever suppresses color.
	ColorNever
)

// ParseColor maps a --color value onto a ColorMode. Unknown values fall back
// to ColorAuto.
func ParseColor(value string) ColorMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "always":
		return ColorAlways
	case "never":
		return ColorNever
	default:
		return ColorAuto
	}
}

// Interactive reports whether f can host a transient progress line. It rejects
// CI and dumb terminals even when f is a terminal.
func Interactive(f *os.File) bool {
	if os.Getenv("CI") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// Enabled resolves mode for f. Auto honors NO_COLOR, TERM=dumb, and CI, then
// requires f to be a terminal so redirected output stays free of escapes.
func Enabled(mode ColorMode, f *os.File) bool {
	switch mode {
	case ColorAlways:
		return true
	case ColorNever:
		return false
	}
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" || os.Getenv("CI") != "" {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// Paint wraps s in code when enabled.
func Paint(enabled bool, code, s string) string {
	if !enabled || s == "" {
		return s
	}
	return code + s + Reset
}
