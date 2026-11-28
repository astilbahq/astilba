package agent

import (
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/pipeline"
)

// Record is the journal's record of one command: what it was sent and what it reports.
type Record struct {
	Command      api.ExecutionCommand
	Report       api.AgentReport
	Checkpoint   string
	Acknowledged bool
	AcceptedAt   *time.Time `json:",omitempty"`
	// StartedAt is when this host first took the command up under its execution lock, after any
	// wait for the host. The client accepts a command when it polls, before that wait.
	StartedAt *time.Time                 `json:",omitempty"`
	Railpack  *pipeline.PreparedRailpack `json:",omitempty"`
	// ValuesWanted says the running command waits for management to release its values again.
	ValuesWanted bool `json:",omitempty"`
	// Cause is why a restore that began changing this server failed, kept while the agent is
	// stopped before it could remove the restore's containers, so its next start settles it
	// with that cause; see settleRecovery. Agents that don't know it settle it with the cause
	// an interrupted restore has.
	Cause string `json:",omitempty"`
}
