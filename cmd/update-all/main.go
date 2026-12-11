// Command update-all updates package managers and developer tools.
package main

import (
	"fmt"
	"os"

	"github.com/cruffinoni/goreleasekit/buildinfo"
	"github.com/cruffinoni/update-all/internal/cli"
)

func main() {
	root := cli.NewRoot(buildinfo.Read().Version)
	if err := root.Execute(); err != nil {
		if cli.ExitCode(err) == 1 && err.Error() != "exit 1" {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		os.Exit(cli.ExitCode(err))
	}
}
