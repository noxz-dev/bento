package catalog

import (
	"regexp"
	"slices"
	"strings"

	"bento/internal/core"
)

var templateRE = regexp.MustCompile(`\{\{\s*([^{}]*?)\s*\}\}`)

// ExpandTemplate replaces every {{ key }} of s with what lookup returns. The
// result is sensitive when one of the parts is, and names those parts.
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
		if part.Sensitive {
			v.Sensitive = true
			v.Pieces = append(append(v.Pieces, part.V), part.Pieces...)
		}
		last = m[1]
	}
	if err := literal(s[last:]); err != nil {
		return v, err
	}
	v.V = out.String()
	slices.Sort(v.Pieces)
	v.Pieces = slices.Compact(slices.DeleteFunc(v.Pieces, func(p string) bool { return p == "" || p == v.V }))
	if len(v.Pieces) == 0 {
		v.Pieces = nil
	}
	return v, nil
}
