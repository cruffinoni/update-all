// Package cli builds the update-all command tree and runs updater jobs.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cruffinoni/goreleasekit/buildinfo"
	"github.com/cruffinoni/update-all/internal/agent"
	"github.com/cruffinoni/update-all/internal/config"
	"github.com/cruffinoni/update-all/internal/dashboard"
	"github.com/cruffinoni/update-all/internal/preflight"
	"github.com/cruffinoni/update-all/internal/runner"
	"github.com/cruffinoni/update-all/internal/selfupdate"
	"github.com/cruffinoni/update-all/internal/terminal"
	"github.com/cruffinoni/update-all/internal/ui"
	"github.com/cruffinoni/update-all/internal/updater"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/sync/errgroup"
)

type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// labels parses a comma-separated list into lowercase slug labels.
func labels(s string) map[string]bool {
	out := map[string]bool{}
	for _, label := range strings.Split(s, ",") {
		label = strings.ToLower(strings.TrimSpace(label))
		if label != "" {
			out[label] = true
		}
	}
	return out
}

// filter keeps the updaters selected by the OS, only, and skip options.
func filter(all []updater.Updater, options config.Options) []updater.Updater {
	only := labels(options.Only)
	skip := labels(options.Skip)
	out := make([]updater.Updater, 0, len(all))
	for _, u := range all {
		if u.RequiresOS && !options.OS {
			continue
		}
		slug := strings.ToLower(u.Label)
		if len(only) > 0 && !only[slug] {
			continue
		}
		if skip[slug] {
			continue
		}
		out = append(out, u)
	}
	return out
}

// interruptContext cancels ctx on the first SIGINT, SIGTERM, or SIGHUP. A
// second signal restores the terminal and exits immediately.
func interruptContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	var once sync.Once
	var group errgroup.Group
	stop := func() {
		once.Do(func() {
			close(done)
			cancel()
		})
		_ = group.Wait()
	}
	group.Go(func() error {
		select {
		case <-ctx.Done():
			signal.Stop(signals)
			return nil
		case <-signals:
		}
		cancel()
		select {
		case <-done:
			signal.Stop(signals)
		case <-signals:
			terminal.Restore()
			fmt.Fprint(os.Stdout, "\x1b[?25h\n")
			os.Exit(130)
		}
		return nil
	})
	return ctx, stop
}

// isReleaseBuild reports whether the running binary came from the release
// pipeline. Development, local and GoReleaser snapshot builds were never
// published, so they must not advertise or install a "newer" release. Tests
// replace it to simulate both kinds of build.
var isReleaseBuild = buildinfo.IsRelease

// selfUpdateCheckEnabled reports whether an automatic release check may run.
// Only release builds qualify: an unpublished build would announce a bogus
// update, and the check contacts GitHub.
func selfUpdateCheckEnabled(release, terminal bool, skipEnv string) bool {
	return release && terminal && skipEnv == ""
}

// askSelfUpdate, selfUpdateTerminal, and updateSelf are replaced by tests to
// exercise self-update flows without a live GitHub release or terminal.
var (
	askSelfUpdate      = selfupdate.AskUpdate
	selfUpdateTerminal = runner.IsTerminal
	updateSelf         = selfupdate.Update
)

func runSelfUpdate(ctx context.Context, version string, plain bool) error {
	if !selfUpdateCheckEnabled(isReleaseBuild(), selfUpdateTerminal(), os.Getenv(selfupdate.SkipEnv)) {
		return nil
	}
	if update, declined := askSelfUpdate(ctx, version); update {
		updated, err := updateSelf(ctx, version, plain)
		switch {
		case err != nil:
			fmt.Println("⚠ Self-update failed — continuing with the current version.")
		case !updated:
			fmt.Println("update-all is already up to date.")
		default:
			exe, e := os.Executable()
			if e != nil {
				fmt.Printf("⚠ Could not re-exec update-all: %v\n", e)
				return nil
			}
			env := append(os.Environ(), selfupdate.SkipEnv+"=1")
			return syscall.Exec(exe, os.Args, env)
		}
		return nil
	} else if declined != "" {
		if err := selfupdate.MarkDeclined(declined); err != nil {
			fmt.Printf("⚠ Could not record declined version: %v\n", err)
		}
		fmt.Println("Run 'update-all update' to update later.")
	}
	return nil
}

// newOSUpdater builds the built-in OS update pass from platform commands.
func newOSUpdater(commands []string) updater.Updater {
	steps := make([]updater.Step, 0, len(commands))
	for _, command := range commands {
		steps = append(steps, updater.Step{Run: command, Prompt: updater.PromptSudo})
	}
	return updater.Updater{
		Label:       "OS",
		Name:        "OS",
		Description: "system updates",
		Steps:       steps,
		Check:       func(context.Context) error { return nil },
		Sequential:  true,
		NeedsSudo:   true,
		ErrorLines:  20,
		Shell:       updater.ShellLogin,
	}
}

// run executes the selected updaters and prints the failure, summary, and
// version reports.
func run(ctx context.Context, options config.Options, version string) error {
	ctx, cancel := interruptContext(ctx)
	defer cancel()
	color := ui.Enabled(ui.ParseColor(options.Color), os.Stdout)
	// Clean up askpass sessions left behind by a killed run.
	runner.SweepAskpass(24 * time.Hour)
	all, err := updater.Load(options.PluginDir)
	if err != nil {
		return err
	}

	if err := runSelfUpdate(ctx, version, options.Plain); err != nil {
		return err
	}
	if ctx.Err() != nil {
		fmt.Println(ui.Paint(color, ui.Yellow, "Run cancelled."))
		return &exitError{code: 130}
	}
	workers := options.Jobs
	if workers <= 0 {
		workers = runtime.NumCPU()
		if workers > 6 {
			workers = 6
		}
		if workers < 1 {
			workers = 4
		}
	}
	selected := filter(all, options)
	status := preflight.NewReporter(os.Stderr, !options.Plain && ui.Interactive(os.Stderr), ui.Enabled(ui.ParseColor(options.Color), os.Stderr))
	available := preflight.Select(ctx, selected, status)
	var sequential, parallel []updater.Updater
	needsSudo := false
	for _, u := range available {
		if u.Sequential {
			sequential = append(sequential, u)
		} else {
			parallel = append(parallel, u)
		}
		if u.UsesSudo() {
			needsSudo = true
		}
	}
	if ctx.Err() != nil {
		fmt.Println(ui.Paint(color, ui.Yellow, "Run cancelled."))
		return &exitError{code: 130}
	}
	var osUpdater *updater.Updater
	if options.OS {
		key := "apt"
		if runtime.GOOS == "darwin" {
			key = "softwareupdate"
		}
		commands, supported := runner.OSCommands()
		if supported && updater.AvailableContext(ctx, key) {
			u := newOSUpdater(commands)
			osUpdater = &u
			needsSudo = true
		}
	}
	var dash *dashboard.Dashboard
	var sink runner.Sink
	if !options.Plain && dashboard.Supported() {
		specs := make([]dashboard.JobSpec, 0, len(sequential)+len(parallel)+1)
		for _, u := range sequential {
			specs = append(specs, dashboard.JobSpec{Label: u.Label, Name: u.DisplayName(), Description: u.Description})
		}
		for _, u := range parallel {
			specs = append(specs, dashboard.JobSpec{Label: u.Label, Name: u.DisplayName(), Description: u.Description})
		}
		if osUpdater != nil {
			specs = append(specs, dashboard.JobSpec{Label: osUpdater.Label, Name: osUpdater.DisplayName(), Description: osUpdater.Description})
		}
		dash = dashboard.New(specs, dashboard.Options{Out: os.Stdout, Color: color, Workers: workers, OS: options.OS, Sudo: needsSudo})
		dash.Start()
		defer dash.Stop()
		sink = dash
	} else {
		plain := runner.NewPlainSink(os.Stdout)
		parallelLabels := make([]string, 0, len(parallel))
		for _, u := range parallel {
			parallelLabels = append(parallelLabels, u.Label)
		}
		plain.SetParallel(parallelLabels)
		sink = plain
		fmt.Printf("update-all  ·  %d workers", workers)
		if options.OS {
			fmt.Print("  ·  os on")
		}
		fmt.Println()
		fmt.Println()
	}
	if options.LogFile != "" {
		logSink, logErr := runner.NewLogSink(options.LogFile, sink)
		if logErr != nil {
			return logErr
		}
		defer logSink.Close()
		sink = logSink
	}
	broker := runner.NewBroker(func(promptCtx context.Context, reason string) (string, error) {
		if dash != nil {
			dash.Pause()
		}
		defer func() {
			if dash != nil {
				dash.Resume()
			}
		}()
		fmt.Fprintln(os.Stderr, "sudo password required")
		if reason != "" {
			fmt.Fprintln(os.Stderr, reason)
		}
		return runner.ReadPassword(promptCtx, "  sudo password: ")
	})
	started := time.Now()
	if needsSudo {
		if dash == nil {
			fmt.Println("⚠ sudo required — enter your password once:")
		}
		if err := runner.VerifySudoContext(ctx, broker, sink); err != nil {
			if dash != nil {
				dash.Stop()
			}
			if errors.Is(err, context.Canceled) {
				fmt.Println(ui.Paint(color, ui.Yellow, "Run cancelled."))
				return &exitError{code: 130}
			}
			return fmt.Errorf("sudo authentication failed — aborting before running any updaters: %w", err)
		}
		if dash != nil {
			dash.SetSudo(true)
		}
	}
	seqResults := runner.RunSequentialContext(ctx, sequential, broker, sink)
	var parResults []runner.Result
	if ctx.Err() == nil {
		parResults = runner.RunParallelContext(ctx, parallel, workers, broker, sink)
	}
	var osResults []runner.Result
	if osUpdater != nil && ctx.Err() == nil {
		osResults = runner.RunSequentialContext(ctx, []updater.Updater{*osUpdater}, broker, sink)
	}
	results := append(append(seqResults, parResults...), osResults...)
	cancelled := ctx.Err() != nil
	for _, result := range results {
		if result.Cancelled {
			cancelled = true
		}
	}
	if dash != nil {
		dash.Finish(cancelled)
		dash.Stop()
	}
	runner.PrintFailures(os.Stdout, results, color)
	_, fail := runner.ResultsSummary(results)
	elapsed := time.Since(started)
	if len(results) > 0 {
		runner.PrintSummary(os.Stdout, results, elapsed, color)
	}
	if cancelled {
		fmt.Println(ui.Paint(color, ui.Yellow, "Run cancelled."))
		return &exitError{code: 130}
	}
	fmt.Println()
	fmt.Println("Versions")
	runner.PrintVersionsContext(ctx, func(s string) { fmt.Println(s) })
	if ctx.Err() != nil {
		fmt.Println(ui.Paint(color, ui.Yellow, "Run cancelled."))
		return &exitError{code: 130}
	}
	if fail > 0 {
		return &exitError{code: 1}
	}
	return nil
}

func newUpdateCommand(version string) *cobra.Command {
	return &cobra.Command{Use: "update", Short: "Update update-all from GitHub Releases", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := interruptContext(cmd.Context())
		defer cancel()
		updated, err := updateSelf(ctx, version, false)
		if err != nil {
			return err
		}
		if !updated {
			fmt.Fprintln(cmd.OutOrStdout(), "update-all is already up to date.")
			return nil
		}
		fmt.Fprintln(cmd.OutOrStdout(), "update-all updated successfully.")
		return nil
	}}
}

// NewRoot builds the root command with global flags and the update subcommand.
func NewRoot(version string) *cobra.Command {
	var uninstallAgent, noOS bool
	var v *viper.Viper
	root := &cobra.Command{
		Use: "update-all", Version: version, Short: "Update package managers and developer tools",
		SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("unexpected arguments: %s", strings.Join(args, " "))
			}
			if uninstallAgent {
				return agent.Uninstall()
			}
			options := config.Load(v)
			if noOS {
				options.OS = false
			}
			return run(cmd.Context(), options, version)
		},
	}
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	root.Flags().Bool("os", false, "Include OS system updates (sudo may be required depending on the packages updated)")
	root.Flags().BoolVar(&noOS, "no-os", false, "Do not include OS system updates")
	root.Flags().Int("jobs", 0, "Maximum number of parallel workers")
	root.Flags().String("only", "", "Run only these comma-separated updater slugs")
	root.Flags().String("skip", "", "Skip these comma-separated updater slugs")
	root.Flags().Bool("plain", false, "Disable the inline progress dashboard")
	root.Flags().String("color", "auto", "Colorize output: auto, always, or never")
	root.Flags().String("log-file", "", "Write every tool's complete output to this file")
	root.Flags().String("plugin-dir", "", "Load external updater manifests from this directory")
	root.Flags().BoolVar(&uninstallAgent, "uninstall-agent", false, "Remove a previously installed scheduler")
	v = config.NewViper(root)
	root.AddCommand(newUpdateCommand(version))
	return root
}

// ExitCode maps a command error to the process exit status.
func ExitCode(err error) int {
	if exit, ok := errors.AsType[*exitError](err); ok {
		return exit.code
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	if err != nil {
		return 1
	}
	return 0
}
