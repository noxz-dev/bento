package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	mask = "[redacted]" // what core.Value prints for a sensitive value

	// Every pattern is at least this long, so its first bytes fill one uint64
	// and a text is searched for all patterns with one lookup per byte.
	prefixLen = 8
)

// Redactor replaces known secret values in text. It is safe for concurrent use.
//
// It knows each value as it is, escaped for a URL or a JSON string, and in Base64
// on its own or as part of a longer encoded text. It also knows each line of a
// value with several lines, because logs arrive line by line, and the password
// inside a value that is a URL. It sees one string at a time: a value split over
// two calls is not found.
type Redactor struct {
	byPrefix map[uint64][]pattern
}

type pattern struct {
	text string
	// A Base64 character at either end can mix bits of the value with bits of its
	// neighbour. It is not part of text, but is replaced with it.
	before, after bool
}

// NewRedactor ignores values shorter than MinLength characters.
func NewRedactor(values []string) *Redactor {
	r := &Redactor{byPrefix: map[uint64][]pattern{}}
	seen := map[pattern]bool{}
	add := func(p pattern) {
		if len(p.text) < prefixLen || seen[p] {
			return
		}
		seen[p] = true
		k := binary.BigEndian.Uint64([]byte(p.text[:prefixLen]))
		r.byPrefix[k] = append(r.byPrefix[k], p)
	}
	for _, v := range expand(values) {
		for _, form := range escapedForms(v) {
			add(pattern{text: form})
		}
		for _, p := range base64Forms(v) {
			add(p)
		}
	}
	return r
}

// expand adds the parts of a value that can show up without the rest.
func expand(values []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		if utf8.RuneCountInString(v) >= MinLength && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, v := range values {
		add(v)
		if strings.ContainsAny(v, "\r\n") {
			for line := range strings.FieldsFuncSeq(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
				add(line)
			}
		}
		if password := urlPassword(v); password != "" {
			add(password)
			if plain, err := url.PathUnescape(password); err == nil {
				add(plain)
			}
		}
	}
	return out
}

// urlPassword does not use url.Parse, which refuses the host lists that MongoDB
// and PostgreSQL allow.
func urlPassword(v string) string {
	_, rest, _ := strings.Cut(v, "://")
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return ""
	}
	_, password, _ := strings.Cut(rest[:at], ":")
	return password
}

func escapedForms(v string) []string {
	query := url.QueryEscape(v)
	percent := strings.ReplaceAll(query, "+", "%20")
	forms := []string{
		v, query, percent, url.PathEscape(v),
		// encodeURIComponent leaves these as they are.
		strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(percent),
		strings.TrimPrefix(url.UserPassword("", v).String(), ":"),
		jsonForm(v, true), jsonForm(v, false),
	}
	for _, f := range forms {
		forms = append(forms, lowerHex(f))
	}
	return forms
}

func jsonForm(v string, escapeHTML bool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(escapeHTML)
	if enc.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(b.String(), `"`), "\"\n")
}

// lowerHex writes %2F as %2f, as some libraries do.
func lowerHex(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			copy(b[i+1:i+3], bytes.ToLower(b[i+1:i+3]))
			i += 2
		}
	}
	return string(b)
}

// base64Forms returns the characters that depend on v alone, for v starting at
// each of the three positions in a group of three bytes.
func base64Forms(v string) []pattern {
	var out []pattern
	for offset := range 3 {
		padded := append(make([]byte, offset), v...)
		first := (offset*8 + 5) / 6
		end := len(padded) * 8 / 6
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			out = append(out, pattern{
				text:   enc.EncodeToString(padded)[first:end],
				before: offset != 0,
				after:  len(padded)%3 != 0,
			})
		}
	}
	return out
}

func (r *Redactor) Redact(s string) string {
	if r == nil || len(r.byPrefix) == 0 || len(s) < prefixLen {
		return s
	}
	var out strings.Builder
	copied := 0          // s[:copied] is in out
	start, end := -1, -1 // the match being extended
	flush := func() {
		out.WriteString(s[copied:start])
		out.WriteString(mask)
		copied = end
	}
	var window uint64
	for i := range len(s) {
		window = window<<8 | uint64(s[i])
		at := i - prefixLen + 1
		if at < 0 {
			continue
		}
		for _, p := range r.byPrefix[window] {
			if !strings.HasPrefix(s[at:], p.text) {
				continue
			}
			from, to := at, at+len(p.text)
			if p.before && from > 0 && isBase64(s[from-1]) {
				from--
			}
			if p.after && to < len(s) && isBase64(s[to]) {
				to++
			}
			if start >= 0 && from > end {
				flush()
				start = -1
			}
			if start < 0 {
				start = from
			}
			start, end = max(min(start, from), copied), max(end, to)
		}
	}
	if start < 0 {
		return s
	}
	flush()
	out.WriteString(s[copied:])
	return out.String()
}

func isBase64(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("+/-_", c) >= 0
}
