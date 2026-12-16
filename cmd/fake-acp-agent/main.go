// Command fake-acp-agent is the scripted ACP agent of the end-to-end test.
package main

import (
	"os"

	"github.com/cdupuis/sbx-ahp/internal/testing/fakeacp"
)

func main() {
	os.Exit(fakeacp.Run(fakeacp.Config{Getenv: os.Getenv}, os.Stdin, os.Stdout, nil))
}
