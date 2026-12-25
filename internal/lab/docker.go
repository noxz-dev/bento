package lab

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// docker runs one command and returns what it printed, without the last newline.
func docker(ctx context.Context, args ...string) (string, error) {
	return command(ctx, "", nil, "docker", args...)
}

func command(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(cmd.Environ(), env...)
	}
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w\n%s", name, args[0], err, tail(strings.TrimSpace(problem.String()+out.String()), 4000))
	}
	return strings.TrimSpace(out.String()), nil
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// startRegistry runs a real registry on a free loopback port and puts the nginx
// image in it, because components run images of the platform's registry only.
func (l *Lab) startRegistry(ctx context.Context) error {
	for _, image := range []string{registryImage, nginxImage} {
		if _, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", image); err != nil {
			if _, err := docker(ctx, "pull", "-q", image); err != nil {
				return err
			}
		}
	}
	name, port := "bento-lab-"+l.ID+"-registry", ""
	if l.opts.RegistryPort != 0 {
		port = strconv.Itoa(l.opts.RegistryPort)
	}
	if _, err := docker(ctx, "run", "-d", "--restart", "unless-stopped", "--name", name, "--label", label+"="+l.ID, "-p", "127.0.0.1:"+port+":5000", registryImage); err != nil {
		return err
	}
	out, err := docker(ctx, "port", name, "5000")
	if err != nil {
		return err
	}
	l.Registry, _, _ = strings.Cut(out, "\n")
	if err := waitHTTP(ctx, "http://"+l.Registry+"/v2/"); err != nil {
		return err
	}
	return push(ctx, nginxImage, l.Registry+"/"+registryPath+"/"+nginxImage)
}

// push copies a local image into the registry and drops the extra local name.
func push(ctx context.Context, image, target string) error {
	if image != target {
		if _, err := docker(ctx, "tag", image, target); err != nil {
			return err
		}
	}
	_, err := docker(ctx, "push", "-q", target)
	_, untag := docker(context.WithoutCancel(ctx), "rmi", target)
	return errors.Join(err, untag)
}

func waitHTTP(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", res.StatusCode)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s does not answer: %w", url, err)
		case <-tick.C:
		}
	}
}

// remove deletes what carries the lab's label or the prefix of its Bento, which
// both hold a random part, and the images of its registry. A registry with a
// chosen port may share its address with other images, so only the lab's path counts.
func remove(s state) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var errs []error
	each := func(del []string, list ...string) {
		out, err := docker(ctx, list...)
		if err != nil {
			errs = append(errs, err)
			return
		}
		var names []string
		for name := range strings.FieldsSeq(out) {
			// Docker's name filters match any part of a name.
			if list[0] == "ps" || strings.HasPrefix(name, s.Prefix+"-") || list[0] == "images" && strings.HasPrefix(name, s.Registry+"/"+registryPath+"/") {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			_, err = docker(ctx, append(del, names...)...)
			errs = append(errs, err)
		}
	}
	each([]string{"rm", "-f", "-v"}, "ps", "-aq", "--filter", "label=bento.prefix="+s.Prefix)
	each([]string{"rm", "-f", "-v"}, "ps", "-aq", "--filter", "label="+label+"="+s.ID)
	each([]string{"network", "rm"}, "network", "ls", "--format", "{{.Name}}", "--filter", "name="+s.Prefix+"-")
	each([]string{"volume", "rm"}, "volume", "ls", "-q", "--filter", "name="+s.Prefix+"-")
	if s.Registry != "" {
		// No reference filter: it leaves out images that were pulled by digest.
		each([]string{"rmi", "-f"}, "images", "--digests", "--format", "{{.Repository}}{{if eq .Tag \"<none>\"}}@{{.Digest}}{{else}}:{{.Tag}}{{end}}")
	}
	return errors.Join(errs...)
}
