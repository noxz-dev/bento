package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/runner"
)

// hog is a component that only the queueing test's branch describes. It
// reserves more than half of what a host has.
const hog = "hog"

func docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out, problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problem
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(out.String()), fmt.Errorf("docker %s: %w\n%s", args[0], err, strings.TrimSpace(problem.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type dockerHost struct {
	arch   string
	memory int64
}

func newDocker(t *testing.T, ctx context.Context) dockerHost {
	t.Helper()
	out, err := docker(ctx, "info", "--format", "{{.MemTotal}}")
	if err != nil {
		t.Fatal(err)
	}
	memory, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	arch, err := docker(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		t.Fatal(err)
	}
	return dockerHost{arch, memory}
}

func (d dockerHost) hogLimit() config.LimitEntry {
	size := config.Bytes(d.memory * 55 / 100)
	return config.LimitEntry{Reserve: size, Memory: size}
}

// freePools finds address ranges that no network on this machine uses.
func (d dockerHost) freePools(t *testing.T, n int) []string {
	t.Helper()
	used := []netip.Prefix{netip.MustParsePrefix(runner.DefaultNetworkPool), netip.MustParsePrefix("10.232.0.0/16")} // of a default installation and of the shop
	ids := strings.Fields(mustDocker(t, "network", "ls", "-q"))
	out := mustDocker(t, append([]string{"network", "inspect", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}"}, ids...)...)
	for f := range strings.FieldsSeq(out) {
		if p, err := netip.ParsePrefix(f); err == nil {
			used = append(used, p)
		}
	}
	var pools []string
	for range 1000 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(233 + rand.IntN(20)), byte(rand.IntN(16) * 16), 0}), 20)
		if !slices.ContainsFunc(used, p.Overlaps) {
			pools, used = append(pools, p.String()), append(used, p)
		}
		if len(pools) == n {
			return pools
		}
	}
	t.Fatal("no free address range for project networks")
	return nil
}

// containers returns the service containers of an environment. Two for one
// service are an error: nothing may run twice.
func (s *stack) containers(t *testing.T, id core.EnvID) map[string]string {
	t.Helper()
	out := mustDocker(t, "ps", "-a", "--no-trunc", "--filter", "label=bento.prefix="+s.lab.Prefix, "--filter", "label=bento.env="+string(id),
		"--filter", "label=com.docker.compose.oneoff=False", "--format", `{{.Label "com.docker.compose.service"}} {{.ID}}`)
	found := map[string]string{}
	for line := range strings.Lines(out) {
		service, container, _ := strings.Cut(strings.TrimSpace(line), " ")
		if found[service] != "" {
			t.Errorf("%s runs twice in %s", service, id)
		}
		found[service] = container
	}
	return found
}

// platform is the container of a shared server.
func (s *stack) platform(service string) string {
	return s.lab.Prefix + "-" + core.PlatformProject + "-" + service + "-1"
}

func (d dockerHost) removeGateImage(t *testing.T, image string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := docker(ctx, "images", "-q", image)
	if err == nil && out != "" {
		_, err = docker(ctx, "rmi", image)
	}
	if err != nil {
		t.Error(err)
	}
}

// leftovers names everything on Docker that carries one of the names.
func (d dockerHost) leftovers(t *testing.T, prefix, labID, registry string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var left []string
	for kind, list := range map[string][]string{
		"container": {"ps", "-a", "--format", "{{.Names}}"},
		"network":   {"network", "ls", "--format", "{{.Name}}"},
		"volume":    {"volume", "ls", "-q"},
		"image":     {"images", "--format", "{{.Repository}}:{{.Tag}}"},
	} {
		out, err := docker(ctx, list...)
		if err != nil {
			t.Error(err)
		}
		for name := range strings.FieldsSeq(out) {
			if strings.HasPrefix(name, prefix+"-") || strings.HasPrefix(name, prefix+"_") || strings.HasPrefix(name, "bento-lab-"+labID) || strings.HasPrefix(name, registry+"/") {
				left = append(left, kind+" "+name)
			}
		}
	}
	slices.Sort(left)
	return left
}

// resources lists what the shared servers hold for this installation, as far as
// the names contain a text: databases, users, roles and vhosts.
func (s *stack) resources(t *testing.T, containing string) []string {
	t.Helper()
	var found []string
	for server, script := range map[string]string{
		"postgres": `psql -U "$POSTGRES_USER" -d postgres -Atc "SELECT datname FROM pg_database UNION ALL SELECT rolname FROM pg_roles"`,
		"mongodb": `mongosh --username="$MONGO_INITDB_ROOT_USERNAME" --password="$MONGO_INITDB_ROOT_PASSWORD" --quiet --eval '
			db.adminCommand({ listDatabases: 1 }).databases.forEach(d => print(d.name));
			db.getSiblingDB("admin").system.users.find().forEach(u => print(u.user))'`,
		"clickhouse": `clickhouse-client --user "$CLICKHOUSE_USER" --password="$CLICKHOUSE_PASSWORD" -q "SELECT name FROM system.databases UNION ALL SELECT name FROM system.users"`,
		"rabbitmq":   `rabbitmqctl -q --no-table-headers list_vhosts && rabbitmqctl -q --no-table-headers list_users`,
	} {
		names := strings.Fields(mustDocker(t, "exec", s.platform(server), "sh", "-c", script))
		if len(names) == 0 {
			t.Errorf("%s lists nothing, not even its own", server)
		}
		for _, name := range names {
			if strings.HasPrefix(name, s.lab.Prefix) && strings.Contains(name, containing) {
				found = append(found, server+" "+name)
			}
		}
	}
	slices.Sort(found)
	return found
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
