// Package wire is the error format of the HTTP API, shared by its two ends and
// by every other handler that answers programs.
package wire

import (
	"encoding/json"
	"errors"
	"net/http"

	"bento/internal/core"
)

// Error is the content of {"error": ...}.
type Error struct {
	Reason      core.Reason   `json:"reason"`
	Message     string        `json:"message"`
	Component   string        `json:"component,omitempty"`
	Missing     []string      `json:"missing,omitempty"`
	Output      string        `json:"output,omitempty"` // see core.Error
	Hint        string        `json:"hint"`
	NextActions []core.Action `json:"next_actions"`
}

type ErrorBody struct {
	Error Error `json:"error"`
}

// Of describes err to a caller. Causes stay out: they may hold internal
// addresses. An error without a reason code says nothing about itself.
func Of(err error) Error {
	e, ok := errors.AsType[*core.Error](err)
	if !ok {
		e = core.Errorf(core.ReasonInternal, "the request failed unexpectedly")
	}
	info := e.Reason.Info()
	return Error{Reason: e.Reason, Message: e.Message, Component: e.Component, Missing: e.Missing, Output: e.Output, Hint: info.Hint, NextActions: info.Actions}
}

func (e Error) Core() *core.Error {
	return &core.Error{Reason: e.Reason, Message: e.Message, Component: e.Component, Missing: e.Missing, Output: e.Output}
}

func WriteError(w http.ResponseWriter, err error) {
	body := Of(err)
	status := body.Reason.Info().HTTP
	switch status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="bento"`)
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "10")
	}
	if body.Reason == core.ReasonRateLimited {
		w.Header().Set("Retry-After", "10")
	}
	WriteJSON(w, status, ErrorBody{body})
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client is gone when this fails
}
