package main

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"
)

// Version is set at build time
var Version = "dev"

func newRootCommand(args []string) *cobra.Command {
	return newRootCommandWithProviders(args, newRepoProviders())
}

func newRootCommandWithProviders(args []string, providers repoProviders) *cobra.Command {
	root := &cobra.Command{
		Use:     "orgit",
		Short:   "orgit is a tool for organising git repositories",
		Version: Version,
	}
	root.AddCommand(newGetCommand(providers), newSyncCommand(providers), newListCommand())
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

// Commands and Cobra handle output. Only the entry point exits the process.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled):
		return 130
	default:
		return 1
	}
}

func main() {
	os.Exit(exitCode(newRootCommand(os.Args[1:]).Execute()))
}
