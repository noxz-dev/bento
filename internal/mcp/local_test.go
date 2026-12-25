package mcp_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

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
		took    time.Duration
		err     error
	}{}
	start := func(_ context.Context, in mcp.LocalStart) (core.ChangeResult, []string, bool, error) {
		got = in
		time.Sleep(answer.took)
		return core.ChangeResult{Name: "shop", Changed: true}, []string{"mind the memory"}, answer.working, answer.err
	}
	s := connectTo(t, func(ctx context.Context, server sdk.Transport) error {
		return mcp.ServeLocal(ctx, ops, start, nil, "test", server)
	})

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
	answer.took = 50 * time.Millisecond
	use(t, s, "start_environment", args{})
	waits := ops.Calls("Wait")
	if limit := waits[len(waits)-1].Args[1].(core.WaitRequest).Timeout.D(); limit > time.Minute-answer.took || limit < 50*time.Second {
		t.Errorf("after a build of %s it waits for %s", answer.took, limit)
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
