package catalog

import "bento/internal/core"

func ParseDescriptor(name string, raw []byte) (core.Descriptor, error) {
	d, err := parseBare(name, raw)
	return WithDefaults(d), err
}
