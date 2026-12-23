package lab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Shop is the platform as it runs without Bento: examples/shop/compose.yaml.
type Shop struct {
	URL string // for a browser

	lab     *Lab
	project string
	files   []string
	env     []string
}

// StartShop starts compose.yaml with the newest images of main, on free ports.
// overrides are further Compose files. Wait for the builds first.
func (l *Lab) StartShop(ctx context.Context, overrides ...string) (*Shop, error) {
	ports, err := FreePorts(2)
	if err != nil {
		return nil, err
	}
	s := &Shop{
		URL: "http://shop.localhost:" + strconv.Itoa(ports[0]), lab: l, project: "bento-lab-" + l.ID + "-shop",
		files: append([]string{filepath.Join(l.examples, "shop", "compose.yaml")}, overrides...),
		env:   []string{"REGISTRY=" + l.Registry, "TAG=main", "SHOP_PORT=" + strconv.Itoa(ports[0]), "AUTH_PORT=" + strconv.Itoa(ports[1])},
	}
	if _, err := s.compose(ctx, "up", "-d", "--quiet-pull"); err != nil {
		return s, err
	}
	return s, waitHTTP(ctx, "http://127.0.0.1:"+strconv.Itoa(ports[0])+"/healthz")
}

func (s *Shop) compose(ctx context.Context, args ...string) (string, error) {
	all := []string{"compose", "-p", s.project}
	for _, f := range s.files {
		all = append(all, "-f", f)
	}
	return command(ctx, "", s.env, "docker", append(all, args...)...)
}

// RunE2E runs the end-to-end job. report is its JUnit file, also when checks failed.
func (s *Shop) RunE2E(ctx context.Context) (report []byte, log string, err error) {
	name := s.project + "-e2e-run"
	log, err = s.compose(ctx, "run", "--name", name, "e2e")
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	file := filepath.Join(s.lab.Dir, "junit.xml")
	_, copied := docker(clean, "cp", name+":/bento/report/junit.xml", file)
	if copied == nil {
		report, copied = os.ReadFile(file)
		_ = os.Remove(file)
	}
	_, removed := docker(clean, "rm", "-f", "-v", name)
	return report, log, errors.Join(err, copied, removed)
}

// Logs are the last lines of every container.
func (s *Shop) Logs(ctx context.Context) string {
	out, err := s.compose(ctx, "logs", "--no-color", "--tail", "20")
	if err != nil {
		return err.Error()
	}
	return out
}

// Stop removes the containers with their data and the network.
func (s *Shop) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := s.compose(ctx, "--profile", "test", "down", "-v", "--remove-orphans", "--timeout", "5")
	return err
}

// Guide tells a person what to do with a new lab.
func (l *Lab) Guide() string {
	port := l.BentoAddr[strings.LastIndex(l.BentoAddr, ":")+1:]
	server := "http://" + l.cfg.ControlHost + ":" + port
	return fmt.Sprintf(`The lab runs until Ctrl-C, which also removes everything it made.

  Git host   %s
  Registry   %s
  Config     %s

Next steps, in another terminal:

  1. Start Bento
     go run ./cmd/bento serve --config %s

  2. Open the dashboard with a one-time link
     go run ./cmd/bento admin-link --config %s

  3. Add this machine as a host; the join asks for the token
     make go linux
     bin/bento login %s
     bin/bento token create runner host1 --platform
     bin/bento runner join %s
     bin/bento runner

  4. Play a feature over two repositories
     go run ./internal/lab/cmd/lab feature gift-wrap
     go run ./internal/lab/cmd/lab status
     go run ./internal/lab/cmd/lab pr show 1
     The environment is http://app-gift-wrap.envs.localhost:%s once it is ready.

  5. Change something, comment, merge
     go run ./internal/lab/cmd/lab push api feature/gift-wrap VERSION=1.1.1-gift-wrap
     go run ./internal/lab/cmd/lab comment 1 "/bento status"
     go run ./internal/lab/cmd/lab merge 2

  6. Work from a checkout
     go run ./internal/lab/cmd/lab checkout /tmp/shop

  7. Let the pipelines report to Bento, with an admin token. Without this, Bento looks for new images by itself
     go run ./internal/lab/cmd/lab connect <token>

All commands: go run ./internal/lab/cmd/lab help
`, l.GitURL, l.Registry, l.Config, l.Config, l.Config, server, server, port)
}
