package importer

import (
	"maps"
	"path"
	"slices"
	"strings"

	"bento/internal/catalog"
	"bento/internal/core"
)

// knownDirectives are the nginx directives that behave in an environment as
// they do elsewhere. Any other one becomes a question.
var knownDirectives = fieldSet(`user worker_processes worker_connections worker_rlimit_nofile events http server location upstream
	listen server_name return rewrite if set map geo try_files index error_page internal default_type types include
	sendfile tcp_nopush tcp_nodelay keepalive keepalive_timeout keepalive_requests types_hash_max_size server_tokens
	client_max_body_size client_body_buffer_size client_body_timeout client_header_timeout client_header_buffer_size
	large_client_header_buffers send_timeout reset_timedout_connection multi_accept use pid daemon error_log access_log log_format
	gzip gzip_types gzip_vary gzip_proxied gzip_comp_level gzip_min_length gzip_buffers gzip_http_version gzip_disable gzip_static
	proxy_pass proxy_set_header proxy_http_version proxy_buffering proxy_buffer_size proxy_buffers proxy_busy_buffers_size
	proxy_read_timeout proxy_send_timeout proxy_connect_timeout proxy_redirect proxy_cache_bypass proxy_no_cache proxy_cookie_path
	proxy_cookie_domain proxy_hide_header proxy_pass_header proxy_pass_request_body proxy_pass_request_headers proxy_request_buffering
	proxy_intercept_errors proxy_next_upstream proxy_next_upstream_tries proxy_next_upstream_timeout proxy_method proxy_max_temp_file_size
	proxy_temp_file_write_size proxy_ignore_headers proxy_set_body grpc_pass grpc_set_header grpc_read_timeout grpc_send_timeout
	auth_request auth_request_set add_header expires limit_req limit_req_zone limit_req_status limit_conn limit_conn_zone
	satisfy allow deny real_ip_header set_real_ip_from real_ip_recursive resolver resolver_timeout least_conn ip_hash hash zone
	absolute_redirect port_in_redirect server_name_in_redirect merge_slashes underscores_in_headers ignore_invalid_headers chunked_transfer_encoding
	break error log_not_found log_subrequest recursive_error_pages root alias fastcgi_pass fastcgi_param client_body_temp_path proxy_temp_path
	fastcgi_temp_path uwsgi_temp_path scgi_temp_path proxy_cache proxy_cache_path proxy_cache_valid proxy_cache_key proxy_cache_use_stale
	ssl_certificate ssl_certificate_key ssl_protocols ssl_ciphers ssl_prefer_server_ciphers ssl_session_cache ssl_session_timeout ssl_session_tickets
	http2 server_names_hash_bucket_size map_hash_bucket_size map_hash_max_size variables_hash_max_size etag if_modified_since`)

func isNginxImage(image string) bool {
	base := path.Base(untagged(image))
	return base == "nginx" || base == "nginx-unprivileged"
}

// isNginxConf reports whether a mount is the config of an nginx container.
func (im *importer) isNginxConf(component string, m mount) bool {
	return isNginxImage(im.image(component)) && strings.HasPrefix(m.target, "/etc/nginx") && strings.HasSuffix(m.source, ".conf")
}

func (im *importer) nginxConfs(component string) []string {
	var out []string
	for _, m := range im.mounts(im.services[component]["volumes"]) {
		if im.isNginxConf(component, m) {
			out = append(out, strings.TrimPrefix(path.Clean(m.source), "./"))
		}
	}
	return out
}

// gateway turns the nginx of the Compose file into a component that is only a
// config file.
func (im *importer) gateway() {
	var candidates []string
	for _, name := range im.names() {
		if im.servers[name] != nil || !isNginxImage(im.image(name)) {
			continue
		}
		if confs := im.nginxConfs(name); len(confs) > 0 || len(im.in.Nginx) > 0 {
			candidates = append(candidates, name)
		}
	}
	if i := slices.IndexFunc(candidates, func(n string) bool {
		return slices.ContainsFunc(im.nginxConfs(n), func(c string) bool { return path.Base(c) == path.Base(im.in.NginxPath) })
	}); i >= 0 {
		im.gate = candidates[i]
	} else if len(candidates) == 1 {
		im.gate = candidates[0]
	}
	for _, name := range candidates {
		if name == im.gate {
			continue
		}
		confs := im.nginxConfs(name)
		if len(confs) == 0 {
			continue
		}
		im.useConf(name, confs[0])
		im.ask(name, "The nginx config %s was not read. Give it to bento init to have its routes and its port in the draft.", confs[0])
	}
	if len(im.in.Nginx) == 0 {
		if im.gate != "" {
			conf := im.nginxConfs(im.gate)[0]
			im.useConf(im.gate, conf)
			im.ask(im.gate, "The nginx config %s was not read. Give it to bento init to have its routes and its port in the draft.", conf)
		}
		return
	}
	conf := path.Clean(im.in.NginxPath)
	if im.in.NginxPath == "" || strings.HasPrefix(conf, "..") || path.IsAbs(conf) {
		conf = path.Join(".bento", "nginx.conf")
	}
	if im.gate == "" {
		im.gate = "gateway"
		if _, taken := im.services[im.gate]; taken {
			im.gate = "nginx"
		}
		im.ask(im.gate, "No service of the Compose file uses this nginx config, so the draft adds one. Does it replace a service that is in the draft as well?")
	}
	im.useConf(im.gate, conf)
	im.ask(im.gate, "The draft expects the nginx config at %s, from the root of the component's repository. Where is it?", conf)
	im.readNginx(im.gate, string(im.in.Nginx))
}

func (im *importer) useConf(name, conf string) {
	old, existed := im.draft.Catalog.Components[name]
	d := core.Descriptor{Component: name, Kind: core.KindService, Origin: core.OriginCentral, Nginx: conf}
	if existed {
		d.Writable, d.Health = old.Writable, old.Health
	}
	// The question about the image does not apply any more.
	im.draft.Questions = slices.DeleteFunc(im.draft.Questions, func(q Question) bool {
		return q.Component == name && strings.HasPrefix(q.Text, "The image ")
	})
	if len(old.Compose.Command) > 0 || len(old.Compose.Entrypoint) > 0 || len(old.Config) > 0 || len(old.Compose.Environment) > 0 {
		im.ask(name, "The nginx service has its own command or variables. An nginx component has only its config; does it depend on them?")
	}
	im.draft.Catalog.Components[name] = catalog.WithDefaults(d)
}

func (im *importer) readNginx(name, conf string) {
	d := im.draft.Catalog.Components[name]
	ds, err := catalog.ParseNginx(conf)
	if err != nil {
		im.ask(name, "The config could not be read to its end: %v. Check it with nginx -t.", err)
	}
	unknown := map[string]int{}
	servers := 0
	var authPaths []string
	catalog.WalkNginx(ds, func(n catalog.NginxDirective, parents []string) {
		if len(parents) > 0 && slices.Contains([]string{"types", "map", "geo"}, parents[len(parents)-1]) {
			return // entries, not directives
		}
		if !knownDirectives[n.Name] {
			if _, seen := unknown[n.Name]; !seen {
				unknown[n.Name] = n.Line
			}
			return
		}
		arg := ""
		if len(n.Args) > 0 {
			arg = n.Args[0]
		}
		switch n.Name {
		case "server":
			if !slices.Contains(parents, "upstream") {
				servers++
			}
		case "include":
			if !strings.HasSuffix(arg, "mime.types") {
				im.ask(name, "The config includes %s, which was not read and does not exist in the standard image. Can its content move into the config?", arg)
			}
		case "ssl_certificate":
			im.ask(name, "The config terminates TLS with %s. Bento does that in front of the environment, and the file does not exist there. Can the server listen without TLS?", arg)
		case "root", "alias":
			im.ask(name, "The config serves files from %s. The standard nginx image does not have them; which service or image does?", arg)
		case "auth_request":
			if arg != "off" && !slices.Contains(authPaths, arg) {
				authPaths = append(authPaths, arg)
			}
		}
	})
	for _, directive := range slices.Sorted(maps.Keys(unknown)) {
		im.ask(name, "The import does not know the directive %s on line %d. Does the standard nginx image support it, and does it work in an environment?", directive, unknown[directive])
	}
	if servers > 1 {
		im.ask(name, "The config has %d server blocks. An environment has its own hostnames; does the right block answer when none of the names match?", servers)
	}

	auth := map[string]bool{}
	for _, p := range authPaths {
		found := false
		for _, u := range catalog.NginxUpstreams(locationsOf(ds, p)) {
			found, auth[u.Host] = true, true
			im.ask(name, "Requests are authenticated by %s. Does it run once for all environments? Then give it scope: shared and list it under needs.shared.", u.Host)
		}
		if !found {
			im.ask(name, "Requests are authenticated at %s, but the draft cannot see which service answers there.", p)
		}
	}
	for _, u := range catalog.NginxUpstreams(ds) {
		host := im.resolveName(u.Host)
		_, known := im.draft.Catalog.Components[host]
		switch {
		case known && host != name:
			if im.draft.Catalog.Components[host].Kind == core.KindService && !slices.Contains(d.Needs.Services, host) {
				d.Needs.Services = append(d.Needs.Services, host)
			}
			if host != u.Host {
				im.ask(name, "The config routes to %s, which is called %s in the draft. Change the name in the config.", u.Host, host)
			}
		case auth[u.Host]:
		default:
			im.ask(name, "The config sends requests to %s on line %d, which is not a service of the Compose file. Is it a shared service, or an outside host that needs egress with protocol: tcp?", u.Host, u.Line)
		}
	}
	slices.Sort(d.Needs.Services)

	d.Expose = &core.Expose{Name: "app", Auth: core.AuthEdge}
	if len(authPaths) > 0 {
		d.Expose.Auth = core.AuthSelf
	} else {
		im.ask(name, "The config does not authenticate requests, so the draft lets bento do it (auth: edge). If the application behind it signs people in itself, set auth: self.")
	}
	d.NginxConf = conf
	d.Health = nil
	d = catalog.WithDefaults(d)
	if ports := catalog.NginxPorts(conf); len(ports) > 1 {
		im.ask(name, "The config listens on the ports %v. The draft exposes %d; is that the one for users?", ports, d.Expose.Port)
	}
	d.NginxConf = ""
	im.draft.Catalog.Components[name] = d
}

// locationsOf returns the location blocks that serve exactly path p, with the
// upstream blocks they refer to.
func locationsOf(ds []catalog.NginxDirective, p string) []catalog.NginxDirective {
	var out []catalog.NginxDirective
	used := map[string]bool{}
	catalog.WalkNginx(ds, func(n catalog.NginxDirective, _ []string) {
		if n.Name == "location" && len(n.Args) > 0 && n.Args[len(n.Args)-1] == p {
			out = append(out, n)
			for _, u := range catalog.NginxUpstreams(n.Block) {
				used[u.Host] = true
			}
		}
	})
	catalog.WalkNginx(ds, func(n catalog.NginxDirective, _ []string) {
		if n.Name == "upstream" && len(n.Args) > 0 && used[n.Args[0]] {
			out = append(out, n)
		}
	})
	return out
}

// expose gives the platform its public hostname when nginx did not.
func (im *importer) expose() {
	candidates := map[string][]int{}
	for _, p := range im.ports {
		if p.component != im.gate && !slices.Contains(candidates[p.component], p.container) {
			candidates[p.component] = append(candidates[p.component], p.container)
		}
	}
	names := slices.Sorted(maps.Keys(candidates))
	if im.gate != "" && im.draft.Catalog.Components[im.gate].Expose != nil {
		if len(names) > 0 {
			im.ask("", "These services publish a port as well: %s. In an environment they are reached through %s. Give a service its own expose entry if it needs its own hostname.", strings.Join(names, ", "), im.gate)
		}
		return
	}
	if im.gate == "" && len(names) == 1 && len(candidates[names[0]]) == 1 {
		d := im.draft.Catalog.Components[names[0]]
		d.Expose = &core.Expose{Name: "app", Port: candidates[names[0]][0]}
		im.draft.Catalog.Components[names[0]] = catalog.WithDefaults(d)
		im.ask(names[0], "This is the only service that publishes a port, so the draft gives it the hostname app-<environment>, with sign-in by bento. Is that right?")
		return
	}
	if len(names) == 0 {
		im.ask("", "No service publishes a port. Which one do people open in the browser? Give it an expose entry.")
		return
	}
	im.ask("", "Which services do people open in the browser? Give each an expose entry, for example { name: app, port: 8080 }. These publish a port: %s.", strings.Join(append(names, im.gateName()...), ", "))
}

func (im *importer) gateName() []string {
	if im.gate == "" {
		return nil
	}
	return []string{im.gate}
}
