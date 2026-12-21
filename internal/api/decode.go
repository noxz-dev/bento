package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
)

func invalid(format string, a ...any) error {
	return core.Errorf(core.ReasonInvalidRequest, format, a...)
}

// body reads the one JSON value of a request. Unknown fields are refused, so a
// misspelled dry_run cannot turn a question into a change. An empty body is the
// zero value.
func body[T any](r *http.Request) (T, error) {
	var v T
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(&v)
	if errors.Is(err, io.EOF) {
		return v, nil
	}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return v, invalid("the body must be sent with Content-Type: application/json")
	}
	if err == nil {
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			return v, nil
		}
		if err == nil {
			err = errors.New("more than one JSON value")
		}
	}
	if e, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return v, invalid("the body is larger than %d bytes", e.Limit)
	}
	if e, ok := errors.AsType[*core.Error](err); ok {
		return v, e
	}
	return v, invalid("the body cannot be read: %s", strings.TrimPrefix(err.Error(), "json: "))
}

// params reads query parameters and remembers the first mistake.
type params struct {
	q   url.Values
	err error
}

func query(r *http.Request, known ...string) *params {
	p := &params{q: r.URL.Query()}
	for name := range p.q {
		if !slices.Contains(known, name) {
			p.err = invalid("unknown query parameter %q", name)
		}
	}
	return p
}

func (p *params) fail(name, want string) {
	if p.err == nil {
		p.err = invalid("query parameter %s must be %s", name, want)
	}
}

func (p *params) str(name string) string { return p.q.Get(name) }

func (p *params) number(name string) int64 {
	v := p.q.Get(name)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		p.fail(name, "a whole number")
	}
	return n
}

func (p *params) flag(name string) bool {
	v := p.q.Get(name)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail(name, "true or false")
	}
	return b
}

func (p *params) time(name string) time.Time {
	v := p.q.Get(name)
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		p.fail(name, "a time such as 2027-01-31T14:00:00Z")
	}
	return t
}
