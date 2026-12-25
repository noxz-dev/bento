package catalog

import (
	"errors"
	"regexp"
	"strings"

	"bento/internal/core"
)

var (
	schemaItemRE    = regexp.MustCompile(`^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=(.*)$`)
	schemaDividerRE = regexp.MustCompile(`^#\s?(---|===)`)
	schemaCallRE    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*\(`)
	schemaPrefixRE  = regexp.MustCompile(`^inferFromPrefix\(\s*["']?([A-Za-z0-9_]*)["']?\s*\)$`)
)

// ParseEnvSchema reads a .env.schema file: the part of the Varlock format that
// says which variables exist, which are required and which are sensitive.
//
// A default that Varlock would compute, such as ref(OTHER) or $OTHER, is left
// empty because nothing in an environment computes it. A condition such as
// @required=forEnv(prod) counts as true.
func ParseEnvSchema(raw []byte) ([]core.SchemaVar, error) {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	root, pending := map[string]string{}, map[string]string{}
	var out []core.SchemaVar
	seen := map[string]bool{}
	for i := 0; i < len(lines); i++ {
		line, number := strings.TrimSpace(lines[i]), i+1
		switch {
		case line == "" || schemaDividerRE.MatchString(line):
			pending = map[string]string{}
			continue
		case line[0] == '#':
			decorators(line[1:], pending)
			if len(out) == 0 {
				decorators(line[1:], root)
			}
			continue
		}
		m := schemaItemRE.FindStringSubmatch(line)
		if m == nil {
			return nil, invalid("", ".env.schema line %d: want NAME=value or a comment", number)
		}
		name := m[1]
		if seen[name] {
			return nil, invalid("", ".env.schema line %d: %s is declared twice", number, name)
		}
		seen[name] = true
		value, err := schemaValue(lines, i, m[2])
		if err != nil {
			return nil, invalid("", ".env.schema line %d: %s: %v", number, name, err)
		}
		i += value.moreLines
		decorators(value.comment, pending)

		v := core.SchemaVar{Name: name, Default: value.text}
		v.Required = root["defaultRequired"] != "false"
		if root["defaultRequired"] == "infer" {
			v.Required = value.text != "" || value.computed
		}
		v.Sensitive = root["defaultSensitive"] != "false"
		if p := schemaPrefixRE.FindStringSubmatch(root["defaultSensitive"]); p != nil {
			v.Sensitive = !strings.HasPrefix(name, p[1])
		}
		flag := func(name string, target *bool, on bool) {
			if val, ok := pending[name]; ok {
				*target = (val != "false") == on
			}
		}
		flag("required", &v.Required, true)
		flag("optional", &v.Required, false)
		flag("public", &v.Sensitive, false)
		flag("sensitive", &v.Sensitive, true)
		out = append(out, v)
		pending = map[string]string{}
	}
	return out, nil
}

// decorators adds the @name=value pairs of a comment to into. A comment that
// does not start with @ is a description.
func decorators(comment string, into map[string]string) {
	s := strings.TrimSpace(comment)
	for strings.HasPrefix(s, "@") {
		end, depth, quote := len(s), 0, byte(0)
		for i := 1; i < len(s); i++ {
			c := s[i]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
				continue
			}
			switch c {
			case '"', '\'', '`':
				quote = c
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
			}
			if depth == 0 && (c == ' ' || c == '\t') {
				end = i
				break
			}
		}
		name, value, ok := strings.Cut(s[1:end], "=")
		if !ok {
			value = "true"
		}
		into[name] = strings.Trim(value, "\"'`")
		s = strings.TrimSpace(s[end:])
	}
}

type schemaDefault struct {
	text      string
	computed  bool   // Varlock would compute it; text is empty
	moreLines int    // lines the value covers after its first one
	comment   string // after the value, may hold decorators
}

func schemaValue(lines []string, at int, first string) (schemaDefault, error) {
	var v schemaDefault
	s := strings.TrimSpace(first)
	nextLine := func() (string, bool) {
		v.moreLines++
		if at+v.moreLines >= len(lines) {
			return "", false
		}
		return lines[at+v.moreLines], true
	}
	for _, q := range []string{"```", `"""`, `"`, `'`, "`"} {
		if !strings.HasPrefix(s, q) {
			continue
		}
		var text strings.Builder
		line := s[len(q):]
		end := closing(line, q)
		for end < 0 {
			text.WriteString(line + "\n")
			var ok bool
			if line, ok = nextLine(); !ok {
				return v, errors.New("the closing quote is missing")
			}
			end = closing(line, q)
		}
		text.WriteString(line[:end])
		rest := strings.TrimSpace(line[end+len(q):])
		if rest != "" && rest[0] != '#' {
			return v, errors.New("unexpected text after the closing quote")
		}
		v.comment = strings.TrimPrefix(rest, "#")
		v.text = text.String()
		if q == `"` || q == "`" {
			v.text = strings.NewReplacer(`\n`, "\n", `\"`, `"`).Replace(v.text)
		}
		if q != "'" && strings.Contains(v.text, "$") {
			v.text, v.computed = "", true
		}
		return v, nil
	}
	if schemaCallRE.MatchString(s) {
		v.computed = true
		var call schemaCall
		for {
			if end := call.close(s); end >= 0 {
				_, v.comment, _ = strings.Cut(s[end:], "#")
				return v, nil
			}
			var ok bool
			if s, ok = nextLine(); !ok {
				return v, errors.New("the closing parenthesis is missing")
			}
		}
	}
	v.text, v.comment, _ = strings.Cut(s, "#")
	v.text = strings.TrimSpace(v.text)
	if v.text == "undefined" {
		v.text = ""
	}
	if strings.Contains(v.text, "$") {
		v.text, v.computed = "", true
	}
	return v, nil
}

// schemaCall finds the end of a call that may cover several lines.
type schemaCall struct {
	depth int
	quote byte
}

// close returns the index of the parenthesis that ends the call, or -1.
func (c *schemaCall) close(line string) int {
	for i := 0; i < len(line); i++ {
		switch b := line[i]; {
		case c.quote != 0:
			if b == '\\' {
				i++
			} else if b == c.quote {
				c.quote = 0
			}
		case b == '"' || b == '\'' || b == '`':
			c.quote = b
		case b == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			return -1
		case b == '(':
			c.depth++
		case b == ')':
			if c.depth--; c.depth == 0 {
				return i
			}
		}
	}
	return -1
}

func closing(body, quote string) int {
	for from := 0; ; {
		i := strings.Index(body[from:], quote)
		if i < 0 {
			return -1
		}
		i += from
		if quote == `"` && i > 0 && body[i-1] == '\\' {
			from = i + 1
			continue
		}
		return i
	}
}

// Lint checks each component against the .env.schema of its repository: every
// required variable needs a value, and every value needs a declaration, because
// a component receives only what its schema declares.
func Lint(components map[string]core.Descriptor) []*core.Error {
	var errs []*core.Error
	for _, name := range sortedKeys(components) {
		d := components[name]
		if len(d.SchemaVars) == 0 {
			continue
		}
		declared := map[string]bool{}
		for _, v := range d.SchemaVars {
			declared[v.Name] = true
			_, static := d.Compose.Environment[v.Name]
			_, generated := d.Config[v.Name]
			if v.Required && v.Default == "" && !static && !generated {
				errs = append(errs, invalid(name, "%s is required by .env.schema but has no value; add it to compose.environment or to config, for example as \"{{ secret.%s }}\"", v.Name, v.Name))
			}
		}
		for _, key := range append(sortedKeys(d.Compose.Environment), sortedKeys(d.Config)...) {
			if !declared[key] {
				errs = append(errs, invalid(name, "%s has a value but .env.schema does not declare it, so the component would not receive it", key))
			}
		}
	}
	return errs
}
