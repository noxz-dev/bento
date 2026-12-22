package local

import (
	"errors"

	"bento/internal/api/wire"
	"bento/internal/core"
)

// hints are the next steps on one's own machine, where the ones of the reason
// codes speak of pipelines, hosts and admins. "" says that the messages of local
// mode have the next step in them.
var hints = map[core.Reason]string{
	core.ReasonInvalidRequest:         "",
	core.ReasonConflict:               "",
	core.ReasonRefNotFound:            "",
	core.ReasonSecretMissing:          "",
	core.ReasonConfirmNeeded:          "",
	core.ReasonRunnerUnavailable:      "",
	core.ReasonNotFound:               "Check the name with bento local ls.",
	core.ReasonGitUnavailable:         "Check the network and your access to the Git host, then repeat the command.",
	core.ReasonRegistryUnavailable:    "Check the network and your docker login, then repeat the command.",
	core.ReasonImageTimeout:           "Get the newest versions of main with bento local up --refresh.",
	core.ReasonImageBuildFailed:       "Correct the cause and run bento local up again.",
	core.ReasonProvisionFailed:        "Read the log of the server with bento local logs, then run bento local redeploy.",
	core.ReasonHealthTimeout:          "Read the log of the named service with bento local logs, fix the cause and run bento local up again.",
	core.ReasonServiceUnhealthy:       "Read the log of the named service with bento local logs. The state clears when it recovers.",
	core.ReasonJobExitNonzero:         "Read the job log with bento local logs, fix the cause and run bento local up again, or reset the data.",
	core.ReasonJobTimeout:             "Read the job log with bento local logs. Raise the timeout in the descriptor if the job needs longer.",
	core.ReasonDataResetRequired:      "The databases hold a migration this checkout does not have. Run bento local reset-data, or switch to a branch that has it.",
	core.ReasonOverrideBehindBaseline: "Merge main into the branch of the checkout or rebase it, then run bento local up again.",
	core.ReasonApplyFailed:            "Read the message, then run bento local redeploy.",
}

func (m *machine) hint(r core.Reason) (string, bool) {
	if r == core.ReasonInternal {
		return "Repeat the command. The background process writes a log to " + m.home.file(logFile) + ".", true
	}
	h, ok := hints[r]
	return h, ok
}

// explain gives an error the next step for this machine.
func (m *machine) explain(err error) error {
	e, ok := errors.AsType[*core.Error](err)
	if !ok {
		return err
	}
	if _, advised := errors.AsType[wire.Advice](err); advised {
		return err
	}
	if h, ok := m.hint(e.Reason); ok {
		return wire.Advice{Err: err, Hint: h}
	}
	return err
}

func (m *machine) advise(st *core.Status) {
	if h, ok := m.hint(st.Reason); ok && st.Hint != "" {
		st.Hint = h
	}
}
