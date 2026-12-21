package catalog

import (
	"regexp"
	"strings"

	"bento/internal/core"
)

var templateRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// ExpandTemplate replaces every {{ key }} of s with what lookup returns. The
// result is sensitive when one of the parts is.
func ExpandTemplate(s string, lookup func(key string) (core.Value, error)) (core.Value, error) {
	var out strings.Builder
	var v core.Value
	last := 0
	literal := func(part string) error {
		if strings.Contains(part, "{{") {
			return core.Errorf(core.ReasonCatalogInvalid, "a {{ is not closed by }}")
		}
		out.WriteString(part)
		return nil
	}
	for _, m := range templateRE.FindAllStringSubmatchIndex(s, -1) {
		if err := literal(s[last:m[0]]); err != nil {
			return v, err
		}
		part, err := lookup(s[m[2]:m[3]])
		if err != nil {
			return core.Value{}, err
		}
		out.WriteString(part.V)
		v.Sensitive = v.Sensitive || part.Sensitive
		last = m[1]
	}
	if err := literal(s[last:]); err != nil {
		return v, err
	}
	v.V = out.String()
	return v, nil
}
