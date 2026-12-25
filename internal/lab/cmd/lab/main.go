// Command lab plays everything around Bento on one machine: Git host, registry,
// pipelines and developers. "lab up" runs it; every other command talks to it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"bento/internal/lab"
)

const usage = `Usage: lab [--dir folder] <command>

  up [--git-port n] [--registry-port n] [--listen n] [--shared-sign-in]
                                           start a lab and keep it running (default command)
  compose                                  run the shop without Bento, from examples/shop/compose.yaml
  clean                                    remove what a crashed lab left behind
  repos <folder> [--listen address] [--token-file file]
                                           no lab: be the Git host of the bare repositories in a folder

With a running lab:
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "lab:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	flags := flag.NewFlagSet("lab", flag.ExitOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage+lab.Usage) }
	dir := flags.String("dir", lab.DefaultDir(), "")
	_ = flags.Parse(os.Args[1:])
	args := flags.Args()
	if len(args) == 0 {
		args = []string{"up"}
	}
	switch args[0] {
	case "help":
		flags.Usage()
		return nil
	case "repos":
		return repos(ctx, args[1:])
	case "clean":
		return lab.Clean(*dir)
	case "up", "compose":
		o := lab.Options{Dir: *dir, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
		up := flag.NewFlagSet(args[0], flag.ExitOnError)
		up.IntVar(&o.GitPort, "git-port", 0, "port of the Git host; 0 picks one")
		up.IntVar(&o.RegistryPort, "registry-port", 0, "port of the registry; 0 lets Docker pick one")
		up.IntVar(&o.Listen, "listen", 0, "port Bento will listen on; 0 picks one")
		up.BoolVar(&o.SharedSignIn, "shared-sign-in", false, "Bento's dashboard uses the shop's auth service")
		_ = up.Parse(args[1:])
		return start(ctx, o, args[0] == "compose")
	}
	return lab.Call(ctx, *dir, args, os.Stdout)
}

func repos(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("name the folder with the repositories")
	}
	flags := flag.NewFlagSet("repos", flag.ExitOnError)
	addr := flags.String("listen", "127.0.0.1:34580", "")
	tokenFile := flags.String("token-file", filepath.Join(args[0], "token"), "")
	_ = flags.Parse(args[1:])
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	return lab.ServeBare(ctx, args[0], *addr, strings.TrimSpace(string(token)), slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

func start(ctx context.Context, o lab.Options, compose bool) (err error) {
	if err := lab.Clean(o.Dir); err != nil { // of an earlier lab that crashed here
		return err
	}
	l, err := lab.New(ctx, o)
	if err != nil {
		return err
	}
	defer func() {
		fmt.Fprintln(os.Stderr, "Removing the lab ...")
		err = errors.Join(err, l.Close())
	}()
	if !compose {
		fmt.Print(l.Guide())
	}
	fmt.Fprintln(os.Stderr, "\nBuilding the images of main ...")
	if err := l.WaitBuilds(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if compose {
			return err
		}
		fmt.Fprintln(os.Stderr, "The lab goes on without these images:", err)
	} else {
		fmt.Fprintln(os.Stderr, "All images are in the registry.")
	}
	if compose {
		shop, failed := l.StartShop(ctx)
		if shop != nil {
			defer func() { err = errors.Join(err, shop.Stop()) }()
		}
		if failed != nil {
			return failed
		}
		fmt.Printf("\nThe shop runs without Bento at %s until Ctrl-C.\n", shop.URL)
	}
	<-ctx.Done()
	return nil
}
