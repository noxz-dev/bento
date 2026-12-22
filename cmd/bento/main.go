// Command bento is the whole product: control service, runner, gate and client.
package main

import (
	"os"

	"bento/internal/cli"
	"bento/internal/serve"
)

func main() {
	cli.Serve, cli.Runner, cli.Gate = serve.Control, serve.Runner, serve.Gate
	os.Exit(cli.Main(os.Args[1:]))
}
