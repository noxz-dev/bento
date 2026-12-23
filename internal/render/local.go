package render

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
)

// StandIn is the container of a local project that answers under the names of
// everything that is not in it.
const StandIn = "bento-stand-in"

// Local renders a project for a developer's machine: without a gate, on one
// ordinary network, with the ports that Bento uses published on 127.0.0.1.
type Local struct {
	// Built are the components whose digest is the ID of an image that the local
	// Docker built, not a digest in the registry.
	Built map[string]bool
	// LeftOut are the services of the platform that this environment does not run.
	LeftOut map[string]core.Descriptor
	// Shared is where each shared service is reached. One without an address
	// answers like a service that was left out.
	Shared map[string]string
	// CA are the certificates that vouch for the https addresses in Shared, as PEM.
	CA string
}

const standInCA = "/run/bento-ca.pem"

// loopback says whether a name means the machine it is used on.
func loopback(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasPrefix(host, "127.") || host == "::1"
}

func published(ports ...int) []string {
	var out []string
	for _, p := range ports {
		if s := "127.0.0.1::" + strconv.Itoa(p); p != 0 && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// servicePorts are where a service may be asked for something.
func servicePorts(d core.Descriptor) []int {
	ports := catalog.NginxPorts(d.NginxConf)
	if d.Expose != nil {
		ports = append(ports, d.Expose.Port)
	}
	if d.Health != nil {
		ports = append(ports, d.Health.Port)
	}
	if d.Shared != nil {
		ports = append(ports, sharedPort(d.Shared))
	}
	return ports
}

// commonPorts are answered for every name, because a descriptor without health
// check and address does not say where its service listens.
var commonPorts = []int{80, 3000, 5000, 8000, 8080, 9000}

// standIn is one nginx for all missing names. On a left-out service it answers
// 503 and says how to start it; to a shared one it forwards as the gate does.
func (r *renderer) standIn() error {
	if _, taken := r.components[StandIn]; taken {
		return invalid(StandIn, "bento uses this name itself")
	}
	ports := map[int]bool{}
	for _, p := range commonPorts {
		ports[p] = true
	}
	missing, forwards := map[string]core.Descriptor{}, map[string]string{}
	for name, d := range r.in.Local.LeftOut {
		if _, runs := r.components[name]; !runs && d.Kind != core.KindJob && d.Scope != core.ScopeShared {
			missing[name] = catalog.WithDefaults(d)
		}
	}
	for _, name := range r.shared {
		d := r.in.Catalog.Components[name]
		if d.Shared == nil {
			return invalid(name, "the central catalog does not say how this shared service is reached")
		}
		if to := r.in.Local.Shared[name]; to != "" {
			forwards[name] = to
		} else {
			missing[name] = d
		}
		ports[sharedPort(d.Shared)] = true
	}
	for _, d := range missing {
		for _, p := range servicePorts(d) {
			ports[p] = true
		}
	}
	// The configs of the gateways know ports that the descriptors do not name.
	for _, d := range r.components {
		ds, _ := catalog.ParseNginx(d.NginxConf)
		for _, u := range catalog.NginxUpstreams(ds) {
			_, left := missing[u.Host]
			if _, shared := forwards[u.Host]; u.Port != 0 && (left || shared) {
				ports[u.Port] = true
			}
		}
	}
	delete(ports, 0)

	conf, err := r.standInConf(slices.Sorted(maps.Keys(ports)), missing, forwards)
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(missing))
	names = slices.AppendSeq(names, maps.Keys(forwards))
	slices.Sort(names)
	for _, n := range names {
		r.p.carrier[n] = StandIn
	}
	networks := m{insideNetwork: m{}}
	if len(names) > 0 {
		networks[insideNetwork] = m{"aliases": names}
	}
	c := container{
		name: StandIn, image: r.cfg.Nginx, trusted: true, limit: core.Limit{Reserve: 16 << 20, Memory: 128 << 20, CPUs: 1}, pids: 256,
		// The ports below 1024 need no right in the network of a container on Docker 20.10 or newer.
		fields: m{"networks": networks, "ports": published(commonPorts[0]), "extra_hosts": []string{config.HostAlias + ":host-gateway"}},
		values: map[string]core.Value{},
	}
	if r.in.Local.CA != "" {
		c.values["BENTO_CA"] = core.Value{V: r.in.Local.CA}
	}
	entry := core.ProjectEntry{Service: StandIn, Kind: core.KindService, Health: &core.Health{Port: commonPorts[0]}}
	r.p.nginx(&c, &entry, core.Descriptor{NginxConf: conf})
	entry.Precheck, entry.ReloadAfter, entry.Reload = nil, nil, nil
	if r.in.Local.CA != "" {
		cmd := c.fields["command"].([]string)
		cmd[2] = `printf '%s\n' "$BENTO_CA" > ` + standInCA + "; " + cmd[2]
	}
	r.p.entries = append(r.p.entries, entry)
	return r.p.add(c)
}

func (r *renderer) standInConf(ports []int, missing map[string]core.Descriptor, forwards map[string]string) (string, error) {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	listen := func(suffix string) {
		for _, p := range ports {
			line("  listen %d%s;", p, suffix)
		}
	}
	line("worker_processes 1;\npid %s/nginx.pid;\nevents {}\nhttp {", nginxDir)
	line("server_tokens off;\nserver_names_hash_bucket_size 128;\naccess_log off;\nerror_log stderr warn;\nresolver 127.0.0.11 valid=10s ipv6=off;\nclient_max_body_size 0;")
	line("map $http_upgrade $connection_upgrade { default upgrade; '' ''; }")
	line("map $http_accept $kind { default text; ~application/json json; }")

	refuse := func(name, text string) {
		// The names are checked and the texts are fixed, so nothing needs escaping.
		line("  default_type text/plain;")
		line("  add_header Retry-After 60 always;")
		line("  if ($kind = json) { return 503 '{\"error\":{\"reason\":\"service_left_out\",\"service\":\"%s\",\"message\":\"%s\"}}'; }", name, text)
		line("  return 503 '%s\\n';", text)
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		line("server {")
		listen("")
		line("  server_name %s;", name)
		refuse(name, r.missingText(name, missing[name]))
		line("}")
	}
	for _, name := range slices.Sorted(maps.Keys(forwards)) {
		u, err := url.Parse(strings.TrimSuffix(forwards[name], "/"))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || strings.ContainsAny(u.String(), " ;{}'\"$\\") {
			return "", invalid(name, "the address %q of the shared service is not a URL", forwards[name])
		}
		host := u.Host
		if loopback(u.Hostname()) {
			host = config.HostAlias
			if u.Port() != "" {
				host += ":" + u.Port()
			}
		}
		line("server {")
		listen("")
		line("  server_name %s;", name)
		for _, p := range controlOnly(r.in.Catalog.Components[name].Shared) {
			line("  location ~* \"^%s([/.;]|$)\" { return 403 'bento: only the control service may call this path\\n'; }", regexp.QuoteMeta(p))
		}
		line("  location / {")
		if u.Scheme == "https" {
			line("    proxy_ssl_server_name on; proxy_ssl_name %s; proxy_ssl_verify on; proxy_ssl_verify_depth 5;", u.Hostname())
			line("    proxy_ssl_trusted_certificate %s;", cmp.Or(map[bool]string{true: standInCA}[r.in.Local.CA != ""], "/etc/ssl/certs/ca-certificates.crt"))
		}
		if loopback(u.Hostname()) {
			// This name comes from /etc/hosts, which only the lookup at start reads.
			path := u.Path
			if path != "" {
				path += "/" // it takes the place of the / of the location
			}
			line("    proxy_pass %s://%s%s;", u.Scheme, host, path)
		} else {
			line("    set $to %s://%s%s;\n    proxy_pass $to$request_uri;", u.Scheme, host, u.Path)
		}
		line("    proxy_http_version 1.1; proxy_buffering off; proxy_request_buffering off; proxy_read_timeout 1h;")
		line("    proxy_set_header Host %s; proxy_set_header Upgrade $http_upgrade; proxy_set_header Connection $connection_upgrade;", u.Host)
		line("    proxy_set_header X-Bento-Environment %s;", r.in.Env.Name)
		line("  }\n}")
	}

	// A gateway may pass on the name of the browser instead of the service's.
	// Then only the port says which one was meant.
	for _, port := range ports {
		var candidates []string
		for name, d := range missing {
			if slices.Contains(servicePorts(d), port) {
				candidates = append(candidates, name)
			}
		}
		slices.Sort(candidates)
		line("server {\n  listen %d default_server;\n  server_name _;", port)
		switch len(candidates) {
		case 0:
			line("  default_type text/plain;\n  return 404 'bento: no service was named; set the Host header to the name of the service\\n';")
		case 1:
			refuse(candidates[0], r.missingText(candidates[0], missing[candidates[0]]))
		default:
			refuse(strings.Join(candidates, ","), "One of these services was left out of this local environment: "+strings.Join(candidates, ", ")+
				". Start what you need with: bento local up NAME")
		}
		line("}")
	}
	line("}")
	return b.String(), nil
}

func (r *renderer) missingText(name string, d core.Descriptor) string {
	if d.Scope == core.ScopeShared {
		return "The address of the shared service " + name + " is not known. Set shared.url or shared.sign_in in the central catalog."
	}
	return "The service " + name + " was left out of this local environment. Start it with: bento local up " + name
}

// platform is what the components are checked against: with the parts of the
// platform that this environment leaves out.
func (in Input) platform() map[string]core.Descriptor {
	if in.Local == nil {
		return in.Revision.Descriptors
	}
	all := maps.Clone(in.Local.LeftOut)
	if all == nil {
		all = map[string]core.Descriptor{}
	}
	maps.Copy(all, in.Revision.Descriptors)
	return all
}

// publish opens the ports that the runner reaches through the gate on a server.
func (r *renderer) publish(name string, d core.Descriptor) {
	if r.in.Local == nil || d.Kind != core.KindService {
		return
	}
	var ports []int
	if d.Expose != nil {
		ports = append(ports, d.Expose.Port)
	}
	if d.Health != nil {
		ports = append(ports, d.Health.Port)
	}
	if len(ports) > 0 {
		r.p.services[name].(m)["ports"] = published(ports...)
	}
}
