package mcp_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"bento/internal/api/apitest"
	"bento/internal/core"
	"bento/internal/mcp"
)

func TestLocalTools(t *testing.T) {
	ops := apitest.New()
	ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Name: "shop", State: core.StateReady}})
	var got mcp.LocalStart
	answer := struct {
		working bool
		err     error
	}{}
	start := func(_ context.Context, in mcp.LocalStart) (core.ChangeResult, []string, bool, error) {
		got = in
		return core.ChangeResult{Name: "shop", Changed: true}, []string{"mind the memory"}, answer.working, answer.err
	}
	server, client := sdk.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = mcp.ServeLocal(ctx, ops, start, nil, "test", server) }()
	s, err := sdk.NewClient(&sdk.Implementation{Name: "agent"}, nil).Connect(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close(); cancel(); <-done }()

	list, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if len(names) != 9 || slices.Contains(names, "extend_environment") || !slices.Contains(names, "start_environment") {
		t.Errorf("the tools are %v", names)
	}
	if text := s.InitializeResult().Instructions; !strings.Contains(text, "checkout") || strings.Contains(text, "push a branch") {
		t.Errorf("the instructions are those of a server: %s", text)
	}

	text, failed := use(t, s, "start_environment", args{"directory": "/work/api", "with": []string{"/work/web"}, "components": []string{"api"}, "refresh": true})
	if failed || !strings.Contains(text, `"ready"`) || !strings.Contains(text, "mind the memory") {
		t.Errorf("start_environment: %s", text)
	}
	if got.Directory != "/work/api" || !got.Refresh || len(got.With) != 1 || len(got.Components) != 1 {
		t.Errorf("the input arrives as %+v", got)
	}
	answer.working = true
	if text, failed := use(t, s, "start_environment", args{}); failed || !strings.Contains(text, "again") {
		t.Errorf("a long build: %s", text)
	}
	answer.err = core.Errorf(core.ReasonImageBuildFailed, "docker build failed")
	if text, failed := use(t, s, "start_environment", args{}); !failed || !strings.Contains(text, string(core.ReasonImageBuildFailed)) {
		t.Errorf("a failed build: %s", text)
	}
}
