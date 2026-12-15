// Command sbx-ahp serves the Agent Host Protocol for the ACP agents in local
// Docker Sandboxes.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"
)

// version is set with -ldflags "-X main.version=...".
var version string

const (
	exitOK       = 0
	exitInternal = 1
	exitUsage    = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version":
		if len(args) > 0 {
			fmt.Fprintln(stderr, "sbx-ahp: version takes no arguments")
			return exitUsage
		}
		printVersion(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "sbx-ahp: unknown command %q\n", cmd)
		return exitUsage
	}
}

func printVersion(w io.Writer) {
	b := readBuild()
	fmt.Fprintf(w, "sbx-ahp %s\n", b.version)
	if b.commit != "" {
		fmt.Fprintf(w, "commit %s\n", b.commit)
	}
	for _, d := range b.deps {
		fmt.Fprintf(w, "%s %s\n", d[0], d[1])
	}
}

type buildInfo struct {
	version string
	commit  string
	deps    [][2]string
}

var reportedDeps = []string{
	"github.com/docker/sandbox-sdk/go",
	"github.com/microsoft/agent-host-protocol/clients/go",
	"github.com/coder/acp-go-sdk",
}

func readBuild() buildInfo {
	b := buildInfo{version: version}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		if b.version == "" {
			b.version = "devel"
		}
		return b
	}
	if b.version == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		b.version = info.Main.Version
	}
	if b.version == "" {
		b.version = "devel"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			b.commit = s.Value
		}
	}
	for _, path := range reportedDeps {
		for _, d := range info.Deps {
			if d.Path == path {
				b.deps = append(b.deps, [2]string{path, d.Version})
			}
		}
	}
	return b
}
