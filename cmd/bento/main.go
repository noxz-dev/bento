// Command bento is the whole product: control service, runner, gate, client and
// local mode.
package main

import (
	"os"

	"bento/internal/cli"
	"bento/internal/local"
	"bento/internal/serve"
)

func main() {
	cli.Serve, cli.Runner, cli.Gate = serve.Control, serve.Runner, serve.Gate
	cli.Local, cli.LocalMCP = local.Command, local.MCP
	os.Exit(cli.Main(os.Args[1:]))
}
