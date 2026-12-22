package core

import (
	"errors"
	"fmt"
)

// Reason is a code from the fixed list every failure is reported with.
type Reason string

const (
	ReasonImageTimeout           Reason = "image_timeout"
	ReasonImageBuildFailed       Reason = "image_build_failed"
	ReasonOverrideBehindBaseline Reason = "override_behind_baseline"
	ReasonDataResetRequired      Reason = "data_reset_required"
	ReasonNoCapacity             Reason = "no_capacity"
	ReasonNoHost                 Reason = "no_host"
	ReasonProvisionFailed        Reason = "provision_failed"
	ReasonCatalogInvalid         Reason = "catalog_invalid"
	ReasonSandboxViolation       Reason = "sandbox_violation"
	ReasonJobExitNonzero         Reason = "job_exit_nonzero"
	ReasonJobTimeout             Reason = "job_timeout"
	ReasonHealthTimeout          Reason = "health_timeout"
	ReasonRouteFailed            Reason = "route_failed"
	ReasonRunnerUnavailable      Reason = "runner_unavailable"
	ReasonApplyFailed            Reason = "apply_failed"
	ReasonServiceUnhealthy       Reason = "service_unhealthy"
	ReasonGateDown               Reason = "gate_down"
	ReasonSharedServerDown       Reason = "shared_server_down"
	ReasonSharedHookFailed       Reason = "shared_hook_failed"
	ReasonTagConflict            Reason = "tag_conflict"
	ReasonGitUnavailable         Reason = "git_unavailable"
	ReasonRegistryUnavailable    Reason = "registry_unavailable"
	ReasonRefNotFound            Reason = "ref_not_found"

	ReasonInvalidName    Reason = "invalid_name"
	ReasonInvalidRequest Reason = "invalid_request"
	ReasonNotFound       Reason = "not_found"
	ReasonConflict       Reason = "conflict"
	ReasonForbidden      Reason = "forbidden"
	ReasonUnauthorized   Reason = "unauthorized"
	ReasonQuotaExceeded  Reason = "quota_exceeded"
	ReasonRateLimited    Reason = "rate_limited"
	ReasonConfirmNeeded  Reason = "confirm_required"
	ReasonSecretMissing  Reason = "secret_missing"
	ReasonInternal       Reason = "internal"
)

// Action is a suggested next step a client can take through the API.
type Action string

const (
	ActionRedeploy     Action = "redeploy"
	ActionResetData    Action = "reset-data"
	ActionPushFix      Action = "push-fix"
	ActionUpdateBranch Action = "update-branch"
	ActionWait         Action = "wait"
	ActionReadLogs     Action = "read-logs"
	ActionDestroyOther Action = "destroy-other"
	ActionFixRequest   Action = "fix-request"
	ActionFixTag       Action = "fix-tag"
	ActionAskAdmin     Action = "ask-admin"
	ActionSignIn       Action = "sign-in"
	ActionConfirm      Action = "confirm"
)

// ReasonInfo is what every reason code comes with: an HTTP status, a next step
// in words, and machine-readable actions.
type ReasonInfo struct {
	HTTP    int
	Hint    string
	Actions []Action
}

var reasons = map[Reason]ReasonInfo{
	ReasonImageTimeout:           {409, "Check that the pipeline built this commit and tagged the image with the full commit hash, then redeploy.", []Action{ActionPushFix, ActionRedeploy}},
	ReasonImageBuildFailed:       {409, "The pipeline reported a failed build. Fix it and push; the new commit resumes the plan.", []Action{ActionPushFix, ActionRedeploy}},
	ReasonOverrideBehindBaseline: {409, "Merge main into the migrator branch or rebase it, then push.", []Action{ActionUpdateBranch}},
	ReasonDataResetRequired:      {409, "The databases hold a migration this version does not have. Reset the data, or push a branch that contains it.", []Action{ActionResetData, ActionPushFix}},
	ReasonNoCapacity:             {409, "The environment is queued and starts when memory frees up. Destroy or stop another one to make room.", []Action{ActionWait, ActionDestroyOther}},
	ReasonNoHost:                 {409, "The environment is queued and starts when a host connects. An admin starts bento runner on a registered host, or registers one with bento token create runner and bento runner join.", []Action{ActionAskAdmin}},
	ReasonProvisionFailed:        {502, "Creating databases or credentials failed. Run bento doctor to check the shared servers, then redeploy.", []Action{ActionRedeploy, ActionAskAdmin}},
	ReasonCatalogInvalid:         {422, "Run bento lint in the repository and fix the descriptor.", []Action{ActionPushFix}},
	ReasonSandboxViolation:       {422, "Remove the named field from the descriptor; the sandbox does not allow it.", []Action{ActionPushFix}},
	ReasonJobExitNonzero:         {409, "Read the job log, fix the cause and push, or reset the data.", []Action{ActionReadLogs, ActionRedeploy, ActionResetData}},
	ReasonJobTimeout:             {409, "Read the job log. Raise the timeout in the descriptor if the job needs longer.", []Action{ActionReadLogs, ActionRedeploy}},
	ReasonHealthTimeout:          {409, "Read the log of the named service, fix the cause and push.", []Action{ActionReadLogs, ActionPushFix, ActionRedeploy}},
	ReasonRouteFailed:            {502, "The service did not answer through the edge proxy. Read its log, then redeploy.", []Action{ActionReadLogs, ActionRedeploy}},
	ReasonRunnerUnavailable:      {503, "The host is not connected. The change continues when it returns or the environment moves.", []Action{ActionWait}},
	ReasonApplyFailed:            {502, "Docker refused the project. Read the message, then redeploy.", []Action{ActionRedeploy, ActionAskAdmin}},
	ReasonServiceUnhealthy:       {409, "Read the log of the named service. The state clears when it recovers.", []Action{ActionReadLogs, ActionRedeploy}},
	ReasonGateDown:               {409, "The gate container is restarting. Redeploy if it does not recover.", []Action{ActionWait, ActionRedeploy}},
	ReasonSharedServerDown:       {503, "A shared server fails its check. Run bento doctor.", []Action{ActionWait, ActionAskAdmin}},
	ReasonSharedHookFailed:       {502, "A shared service refused the new environment. Check its log, then redeploy.", []Action{ActionRedeploy, ActionAskAdmin}},
	ReasonTagConflict:            {409, "Two pull requests of one repository carry this tag. Remove one tag.", []Action{ActionFixTag}},
	ReasonGitUnavailable:         {503, "The Git host cannot be read. Nothing changes until it answers.", []Action{ActionWait}},
	ReasonRegistryUnavailable:    {503, "The registry cannot be read. Bento keeps retrying.", []Action{ActionWait}},
	ReasonRefNotFound:            {404, "Push the branch or commit to the Git host first.", []Action{ActionFixRequest}},
	ReasonInvalidName:            {422, "Use lowercase letters, digits and hyphens, at most 30 characters.", []Action{ActionFixRequest}},
	ReasonInvalidRequest:         {422, "Correct the named field and repeat the request.", []Action{ActionFixRequest}},
	ReasonNotFound:               {404, "Check the name with bento ls.", []Action{ActionFixRequest}},
	ReasonConflict:               {409, "Read the current state and repeat the request.", []Action{ActionFixRequest}},
	ReasonForbidden:              {403, "Ask an owner of the environment or an admin.", []Action{ActionAskAdmin}},
	ReasonUnauthorized:           {401, "Sign in with bento login, or send a valid token.", []Action{ActionSignIn}},
	ReasonQuotaExceeded:          {429, "Destroy one of the environments you own, or ask an admin for a higher limit.", []Action{ActionDestroyOther, ActionAskAdmin}},
	ReasonRateLimited:            {429, "Wait a moment and repeat the request.", []Action{ActionWait}},
	ReasonConfirmNeeded:          {409, "This removes data. Repeat the request with confirm set to true.", []Action{ActionConfirm}},
	ReasonSecretMissing:          {409, "An admin has to set the named secret and grant it to the component.", []Action{ActionAskAdmin}},
	ReasonInternal:               {500, "Repeat the request. Ask an admin to read the control service log if it fails again.", []Action{ActionWait, ActionAskAdmin}},
}

// Queues reports whether the environment waits in line for a place on a host.
func (r Reason) Queues() bool { return r == ReasonNoCapacity || r == ReasonNoHost }

func (r Reason) Info() ReasonInfo {
	if i, ok := reasons[r]; ok {
		return i
	}
	return reasons[ReasonInternal]
}

// Error is a failure with a reason code. Everything that crosses a package
// boundary and can reach a user is one of these.
type Error struct {
	Reason    Reason `json:"reason"`
	Message   string `json:"message"`
	Component string `json:"component,omitempty"`
	// Missing lists migrations for the two schema reasons.
	Missing []string `json:"missing,omitempty"`
	// Output is what a program printed, without secrets. A branch controls it,
	// so it is shown as program output and never as words of Bento.
	Output string `json:"output,omitempty"`
	Cause  error  `json:"-"`
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Reason, e.Message, e.Cause)
	}
	return string(e.Reason) + ": " + e.Message
}
func (e *Error) Unwrap() error { return e.Cause }

func Errorf(r Reason, format string, a ...any) *Error {
	return &Error{Reason: r, Message: fmt.Sprintf(format, a...)}
}

func Wrap(r Reason, cause error, format string, a ...any) *Error {
	return &Error{Reason: r, Message: fmt.Sprintf(format, a...), Cause: cause}
}

// OutputOf is what the program printed that failed, wherever in the chain it is.
func OutputOf(err error) string {
	for e, ok := errors.AsType[*Error](err); ok; e, ok = errors.AsType[*Error](e.Cause) {
		if e.Output != "" {
			return e.Output
		}
	}
	return ""
}

// ReasonOf returns the code of err, or ReasonInternal.
func ReasonOf(err error) Reason {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Reason
	}
	return ReasonInternal
}

func IsReason(err error, r Reason) bool { return err != nil && ReasonOf(err) == r }
