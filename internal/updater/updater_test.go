package updater

import (
	"reflect"
	"strings"
	"testing"
)

func TestCatalogLabelsAndExecutionPasses(t *testing.T) {
	all := All()
	want := []string{"BREW", "APT", "SNAP", "FLATPAK", "MAS", "NPM", "PNPM", "YARN", "PIPX", "RUST", "CARGO", "ASDF", "MISE", "TAILSCALE", "HERMES", "CLAUDE", "OMZ"}
	got := make([]string, 0, len(all))
	sequential := []string{}
	for _, item := range all {
		got = append(got, item.Label)
		if item.Sequential {
			sequential = append(sequential, item.Label)
		}
		if item.Check == nil || len(item.Commands) == 0 || item.Description == "" {
			t.Fatalf("incomplete updater %q", item.Label)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(sequential, []string{"BREW", "APT"}) {
		t.Fatalf("sequential = %v", sequential)
	}
}

func TestBrewCommands(t *testing.T) {
	commands := brewCommands()
	if len(commands) < 5 || commands[0] != "brew update" || commands[len(commands)-1] != "brew doctor || true" {
		t.Fatalf("unexpected brew commands: %v", commands)
	}
}

func TestHermesUpdaterRunsWithoutSudo(t *testing.T) {
	for _, item := range All() {
		if item.Label != "HERMES" {
			continue
		}
		if item.NeedsSudo {
			t.Fatal("Hermes updater must not request sudo")
		}
		for _, command := range item.Commands {
			if strings.Contains(command, "sudo") {
				t.Fatalf("Hermes command must not use sudo: %q", command)
			}
		}
		return
	}
	t.Fatal("Hermes updater not found")
}
