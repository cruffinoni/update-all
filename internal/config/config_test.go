package config

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestFlagOverridesEnvironment(t *testing.T) {
	t.Setenv("UPDATE_ALL_JOBS", "7")
	cmd := &cobra.Command{}
	cmd.Flags().Int("jobs", 0, "")
	if err := cmd.Flags().Set("jobs", "3"); err != nil {
		t.Fatal(err)
	}
	got := Load(NewViper(cmd))
	if got.Jobs != 3 {
		t.Fatalf("jobs = %d, want flag value 3", got.Jobs)
	}
}

func TestEnvironmentProvidesDefault(t *testing.T) {
	t.Setenv("UPDATE_ALL_SKIP", "APT,SNAP")
	cmd := &cobra.Command{}
	cmd.Flags().String("skip", "", "")
	got := Load(NewViper(cmd))
	if got.Skip != "APT,SNAP" {
		t.Fatalf("skip = %q, want APT,SNAP", got.Skip)
	}
}

func TestPlainEnvironment(t *testing.T) {
	t.Setenv("UPDATE_ALL_PLAIN", "true")
	cmd := &cobra.Command{}
	cmd.Flags().Bool("plain", false, "")
	got := Load(NewViper(cmd))
	if !got.Plain {
		t.Fatal("plain = false, want environment value true")
	}
}

func TestPlainFlagOverridesEnvironment(t *testing.T) {
	t.Setenv("UPDATE_ALL_PLAIN", "true")
	cmd := &cobra.Command{}
	cmd.Flags().Bool("plain", false, "")
	if err := cmd.Flags().Set("plain", "false"); err != nil {
		t.Fatal(err)
	}
	got := Load(NewViper(cmd))
	if got.Plain {
		t.Fatal("plain = true, want explicit flag false")
	}
}

func TestPluginDirFromEnvironmentAndFlag(t *testing.T) {
	t.Setenv("UPDATE_ALL_PLUGIN_DIR", "/tmp/from-env")
	cmd := &cobra.Command{}
	cmd.Flags().String("plugin-dir", "", "")
	if got := Load(NewViper(cmd)).PluginDir; got != "/tmp/from-env" {
		t.Fatalf("plugin dir = %q, want environment value", got)
	}
	if err := cmd.Flags().Set("plugin-dir", "/tmp/from-flag"); err != nil {
		t.Fatal(err)
	}
	if got := Load(NewViper(cmd)).PluginDir; got != "/tmp/from-flag" {
		t.Fatalf("plugin dir = %q, want flag value", got)
	}
}
