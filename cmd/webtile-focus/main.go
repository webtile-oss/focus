// Command webtile-focus is a single-binary LSP code intelligence tool and native MCP server.
package main

import (
	"os"

	"github.com/webtile-oss/focus/cmd/webtile-focus/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
