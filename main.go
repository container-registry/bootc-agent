// Command bootc-agent keeps a bootc machine on the image its registry tag
// points to.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run returns the exit code: 0 on success, 1 on failure, 2 on wrong usage.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("bootc-agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if !*showVersion {
		fmt.Fprintln(stderr, "bootc-agent: nothing to run yet, only -version works")
		return 2
	}
	if _, err := fmt.Fprintln(stdout, version); err != nil {
		fmt.Fprintln(stderr, "bootc-agent: write failed:", err)
		return 1
	}
	return 0
}
