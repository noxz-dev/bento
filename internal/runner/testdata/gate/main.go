// Command gate stands in for `bento gate` in the tests of the runner.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"bento/internal/gate"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if os.Args[len(os.Args)-1] == "door" {
		if err := gate.RunDoor(ctx); err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg, err := gate.FromEnv()
	if err == nil {
		err = gate.Run(ctx, cfg)
	}
	if err != nil {
		log.Fatal(err)
	}
}
