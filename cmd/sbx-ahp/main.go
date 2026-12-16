// Command sbx-ahp serves the Agent Host Protocol for the ACP agents in local
// and cloud Docker Sandboxes.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/cdupuis/sbx-ahp/internal/config"
	"github.com/cdupuis/sbx-ahp/internal/token"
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

func processEnv() config.Env {
	dir, _ := os.UserConfigDir()
	return config.Env{Getenv: os.Getenv, ConfigDir: dir}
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
	case "token":
		return runToken(args, stdout, stderr)
	case "serve":
		return runServe(args, stderr)
	case "list":
		return runList(args, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "sbx-ahp: unknown command %q\n", cmd)
		return exitUsage
	}
}

func usageError(stderr io.Writer, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	fmt.Fprintf(stderr, "sbx-ahp: %v\n", err)
	return exitUsage
}

func runToken(args []string, stdout, stderr io.Writer) int {
	c, err := config.ParseToken(args, processEnv(), stderr)
	if err != nil {
		return usageError(stderr, err)
	}
	var tok string
	if c.Rotate {
		if _, err := token.LoadOrCreate(c.TokenFile); err != nil {
			fmt.Fprintf(stderr, "sbx-ahp: token file: %v\n", err)
			return exitUsage
		}
		tok, err = token.Rotate(c.TokenFile)
	} else {
		tok, err = token.LoadOrCreate(c.TokenFile)
	}
	if err != nil {
		fmt.Fprintf(stderr, "sbx-ahp: token file: %v\n", err)
		return exitUsage
	}
	fmt.Fprintln(stdout, tok)
	return exitOK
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
	if ok && b.version == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		b.version = info.Main.Version
	}
	if b.version == "" {
		b.version = "devel"
	}
	if !ok {
		return b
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
