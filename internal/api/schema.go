package api

import (
	"reflect"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

	"bento/internal/core"
)

// schemas describes every request body and the descriptor, by name.
var schemas = sync.OnceValues(func() (any, error) {
	duration := &jsonschema.Schema{Type: "string", Description: "a duration such as 90s, 10m or 72h"}
	opts := &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{reflect.TypeFor[core.Duration](): duration}}
	types := map[string]reflect.Type{
		"CreateRequest": reflect.TypeFor[core.CreateRequest](), "UpdateRequest": reflect.TypeFor[core.UpdateRequest](),
		"RedeployRequest": reflect.TypeFor[core.RedeployRequest](), "RefreshRequest": reflect.TypeFor[dryRunRequest](),
		"RollbackRequest": reflect.TypeFor[rollbackRequest](), "ConfirmRequest": reflect.TypeFor[core.ConfirmRequest](),
		"ResetRequest": reflect.TypeFor[core.ResetRequest](), "SaveDataRequest": reflect.TypeFor[core.SaveDataRequest](),
		"MoveRequest":    reflect.TypeFor[core.MoveRequest](),
		"PreviewComment": reflect.TypeFor[core.PreviewComment](),
		"ExtendRequest":  reflect.TypeFor[extendRequest](),
		"JoinRequest":    reflect.TypeFor[joinRequest](), "LeaveRequest": reflect.TypeFor[joinRequest](), "StopRequest": reflect.TypeFor[dryRunRequest](), "StartRequest": reflect.TypeFor[dryRunRequest](), "WaitRequest": reflect.TypeFor[core.WaitRequest](),
		"RunJobRequest": reflect.TypeFor[core.RunJobRequest](), "TokenRequest": reflect.TypeFor[core.TokenRequest](),
		"SecretRequest": reflect.TypeFor[core.SecretRequest](), "EgressRequest": reflect.TypeFor[core.EgressRequest](),
		"InviteRequest": reflect.TypeFor[core.InviteRequest](), "UserPatch": reflect.TypeFor[core.UserPatch](), "AccessRequest": reflect.TypeFor[core.AccessRequest](),
		"DrainRequest": reflect.TypeFor[drainRequest](), "ImageHint": reflect.TypeFor[ImageHint](), "Descriptor": reflect.TypeFor[core.Descriptor](),
	}
	out := map[string]*jsonschema.Schema{}
	for name, t := range types {
		schema, err := jsonschema.ForType(t, opts)
		if err != nil {
			return nil, core.Wrap(core.ReasonInternal, err, "describe %s", name)
		}
		out[name] = schema
	}
	return map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "$defs": out}, nil
})
