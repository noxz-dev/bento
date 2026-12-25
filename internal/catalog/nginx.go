package catalog

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// NginxDirective is one statement of an nginx config.
type NginxDirective struct {
	Name  string
	Args  []string
	Block []NginxDirective
	Line  int
}

// maxNginxDepth is far above what nginx itself has a use for.
const maxNginxDepth = 64

var errNginxDepth = fmt.Errorf("blocks may be nested %d levels deep at most", maxNginxDepth)

// ParseNginx splits a config into directives. It knows the syntax, not the
// meaning. With an error it returns what it could read.
func ParseNginx(conf string) ([]NginxDirective, error) {
	p := &nginxParser{src: conf, line: 1}
	out := p.block(0)
	return out, p.err
}

type nginxParser struct {
	src  string
	pos  int
	line int
	err  error
}

func (p *nginxParser) block(depth int) []NginxDirective {
	var out []NginxDirective
	var cur []string
	start := 0
	flush := func(body []NginxDirective) {
		if len(cur) > 0 {
			out = append(out, NginxDirective{Name: cur[0], Args: cur[1:], Block: body, Line: start})
		}
		cur = nil
	}
	for {
		word, punct, ok := p.token()
		switch {
		case !ok:
			if depth > 0 {
				p.fail(errors.New("a closing } is missing"))
			} else if len(cur) > 0 {
				p.fail(errors.New("the last directive has no ;"))
			}
			flush(nil)
			return out
		case punct == ';':
			flush(nil)
		case punct == '{':
			if depth == maxNginxDepth {
				p.fail(errNginxDepth)
				p.pos = len(p.src)
				return out
			}
			flush(p.block(depth + 1))
		case punct == '}':
			if depth == 0 {
				p.fail(errors.New("a } has no {"))
				continue
			}
			flush(nil)
			return out
		default:
			if len(cur) == 0 {
				start = p.line
			}
			cur = append(cur, word)
		}
	}
}

func (p *nginxParser) fail(err error) {
	if p.err == nil {
		p.err = fmt.Errorf("nginx config line %d: %w", p.line, err)
	}
}

func (p *nginxParser) token() (word string, punct byte, ok bool) {
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		switch {
		case c == '\n':
			p.line++
			p.pos++
		case c == ' ' || c == '\t' || c == '\r':
			p.pos++
		case c == '#':
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		case c == ';' || c == '{' || c == '}':
			p.pos++
			return "", c, true
		case c == '"' || c == '\'':
			var b strings.Builder
			for p.pos++; p.pos < len(p.src) && p.src[p.pos] != c; p.pos++ {
				if p.src[p.pos] == '\\' && p.pos+1 < len(p.src) {
					p.pos++
				}
				if p.src[p.pos] == '\n' {
					p.line++
				}
				b.WriteByte(p.src[p.pos])
			}
			if p.pos >= len(p.src) {
				p.fail(errors.New("a quote is not closed"))
			}
			p.pos++
			return b.String(), 0, true
		default:
			from := p.pos
			for p.pos < len(p.src) && !strings.ContainsRune(" \t\r\n;", rune(p.src[p.pos])) {
				// ${name} is a variable, any other brace starts a block.
				if p.src[p.pos] == '{' {
					if p.src[p.pos-1] != '$' {
						break
					}
					for p.pos < len(p.src) && p.src[p.pos] != '}' && p.src[p.pos] != '\n' {
						p.pos++
					}
					if p.pos >= len(p.src) || p.src[p.pos] == '\n' {
						break
					}
				}
				p.pos++
			}
			return p.src[from:p.pos], 0, true
		}
	}
	return "", 0, false
}

// WalkNginx calls fn for every directive with the names of its parents, which
// are valid during the call only.
func WalkNginx(ds []NginxDirective, fn func(d NginxDirective, parents []string)) {
	var walk func(ds []NginxDirective, parents []string)
	walk = func(ds []NginxDirective, parents []string) {
		for _, d := range ds {
			fn(d, parents)
			if len(d.Block) > 0 {
				walk(d.Block, append(parents, d.Name))
			}
		}
	}
	walk(ds, nil)
}

// NginxPorts lists the ports a config listens on, in order of appearance.
func NginxPorts(conf string) []int {
	ds, _ := ParseNginx(conf)
	var ports []int
	WalkNginx(ds, func(d NginxDirective, _ []string) {
		if d.Name != "listen" || len(d.Args) == 0 || strings.HasPrefix(d.Args[0], "unix:") {
			return
		}
		addr := d.Args[0]
		port, err := strconv.Atoi(addr[strings.LastIndex(addr, ":")+1:])
		if err != nil {
			port = 80 // an address without a port
		}
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	})
	return ports
}

// NginxUpstream is a host an nginx config sends requests to.
type NginxUpstream struct {
	Host string
	Port int // 0 when the config names none
	Line int
}

// NginxUpstreams lists the hosts behind proxy_pass and its relatives. Names
// that refer to an upstream block are replaced by that block's servers.
func NginxUpstreams(ds []NginxDirective) []NginxUpstream {
	groups := map[string]bool{}
	WalkNginx(ds, func(d NginxDirective, _ []string) {
		if d.Name == "upstream" && len(d.Args) > 0 {
			groups[d.Args[0]] = true
		}
	})
	var out []NginxUpstream
	seen := map[NginxUpstream]bool{}
	add := func(target string, line int) {
		if _, rest, ok := strings.Cut(target, "://"); ok {
			target = rest
		}
		if strings.HasPrefix(target, "unix:") {
			return
		}
		if i := strings.IndexAny(target, "/?"); i >= 0 {
			target = target[:i]
		}
		host, portText, _ := strings.Cut(target, ":")
		if address, ok := strings.CutPrefix(target, "["); ok {
			host, portText, _ = strings.Cut(address, "]")
			portText = strings.TrimPrefix(portText, ":")
		}
		if host == "" || strings.Contains(host, "$") || groups[host] {
			return
		}
		port, _ := strconv.Atoi(portText)
		u := NginxUpstream{Host: host, Port: port}
		if !seen[u] {
			seen[u] = true
			u.Line = line
			out = append(out, u)
		}
	}
	WalkNginx(ds, func(d NginxDirective, parents []string) {
		if len(d.Args) == 0 {
			return
		}
		switch d.Name {
		case "proxy_pass", "grpc_pass", "fastcgi_pass", "uwsgi_pass", "scgi_pass", "memcached_pass":
			add(d.Args[0], d.Line)
		case "server":
			if slices.Contains(parents, "upstream") {
				add(d.Args[0], d.Line)
			}
		case "set":
			if len(d.Args) == 2 && strings.Contains(d.Args[1], "://") {
				add(d.Args[1], d.Line)
			}
		}
	})
	return out
}
