package main

import (
	"os"

	"github.com/spf13/cobra"
)

// Version is set at build time
var Version = "dev"

func newRootCommand(args []string) *cobra.Command {
	root := &cobra.Command{
		Use:     "orgit",
		Short:   "orgit is a tool for organising git repositories",
		Version: Version,
	}
	root.AddCommand(newGetCommand(), newSyncCommand(), newListCommand())
	root.SetArgs(args)
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if !jsonRequested(cmd, args) {
			return err
		}
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		return invalidJSONArguments(cmd, "Invalid flags for "+cmd.CommandPath())
	})
	return root
}

func main() {
	if err := newRootCommand(os.Args[1:]).Execute(); err != nil {
		// Cobra already writes command errors to stderr. Keep stdout usable in pipelines.
		os.Exit(1)
	}
}
