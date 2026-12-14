// Command update-all updates package managers and developer tools.
package main

import (
	"fmt"
	"os"

	"github.com/cruffinoni/goreleasekit/buildinfo"
	"github.com/cruffinoni/update-all/internal/askpass"
	"github.com/cruffinoni/update-all/internal/cli"
)

func main() {
	// sudo runs this binary as its askpass helper; dispatch before Cobra so a
	// helper invocation can never start an update run.
	if askpass.IsHelper(os.Args[0]) {
		os.Exit(askpass.HelperMain(os.Args[0], os.Stdout, os.Stderr))
	}
	root := cli.NewRoot(buildinfo.Read().Version)
	if err := root.Execute(); err != nil {
		if cli.ExitCode(err) == 1 && err.Error() != "exit 1" {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		os.Exit(cli.ExitCode(err))
	}
}
