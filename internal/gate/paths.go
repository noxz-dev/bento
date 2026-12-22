package gate

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var percentRE = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// plainPath reduces an escaped path to one form for comparison: decoded, with
// single slashes, without parameters, in one case. ok is false for a path that
// servers read in different ways, such as one with dot segments or one that is
// encoded twice.
func plainPath(escaped string) (plain string, ok bool) {
	path := percentRE.ReplaceAllStringFunc(escaped, func(s string) string {
		c, _ := url.PathUnescape(s)
		return c
	})
	if percentRE.MatchString(path) || !utf8.ValidString(path) {
		return "", false
	}
	var out strings.Builder
	for segment := range strings.SplitSeq(strings.ReplaceAll(path, `\`, "/"), "/") {
		if end := strings.IndexAny(segment, ";?#\x00"); end >= 0 {
			segment = segment[:end]
		}
		segment = strings.TrimFunc(segment, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
		switch segment {
		case "":
		case ".", "..":
			return "", false
		default:
			out.WriteString("/" + segment)
		}
	}
	// Up and down again, because a few letters have more than two cases.
	return strings.ToLower(strings.ToUpper(out.String())), true
}

// refuse answers 403 for the given paths and what is below them. The service
// behind trusts the environment header there, because it expects only control.
func refuse(paths []string, next http.Handler) (http.Handler, error) {
	if len(paths) == 0 {
		return next, nil
	}
	refused := make([]string, len(paths))
	for i, p := range paths {
		plain, ok := plainPath(p)
		if !ok || !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("the path %q cannot be refused; write it without dot segments and double encoding", p)
		}
		refused[i] = plain
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := plainPath(r.URL.EscapedPath())
		if !ok || r.URL.Opaque != "" {
			http.Error(w, "bento gate: this path can be read in more than one way; send it without dot segments and double encoding", http.StatusForbidden)
			return
		}
		for _, p := range refused {
			// Some frameworks also take the path with a format behind it: /hook.json.
			if rest, below := strings.CutPrefix(path, p); below && (rest == "" || rest[0] == '/' || rest[0] == '.') {
				http.Error(w, "bento gate: only the control service may call this path", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	}), nil
}
