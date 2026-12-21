package main

import (
	"os"

	"github.com/spf13/cobra"
)

// Version is set at build time
var Version = "dev"

var rootCmd = &cobra.Command{
	Use:   "orgit",
	Short: "orgit is a tool for organising git repositories",
}

func main() {
	rootCmd.Version = Version
	if err := rootCmd.Execute(); err != nil {
		// Cobra already writes command errors to stderr. Keep stdout usable in pipelines.
		os.Exit(1)
	}
}
