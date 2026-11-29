package agent

import (
	"context"
	"errors"
	"time"
)

// StopBudget is how long the agent's cleanups may take, all together, once it is asked to
// stop. systemd kills an agent that has not stopped within the unit's TimeoutStopSec, 40
// seconds, and an agent killed mid-cleanup leaves what it was doing uncertain, holding the
// host until an operator inspects it. The rest of the 40 seconds is for recording what the
// cleanups could not finish, which the next start finishes, and for exiting.
const StopBudget = 25 * time.Second

// Stop is the agent's stop request and the budget its cleanups share from then.
type Stop struct {
	asked context.Context
	// spent ends when the budget does, budget after asked ends.
	spent context.Context
}

// NewStop starts budget's clock when asked ends, the agent's stop request.
func NewStop(asked context.Context, budget time.Duration) *Stop {
	spent, cancel := context.WithCancel(context.Background())
	context.AfterFunc(asked, func() { time.AfterFunc(budget, cancel) })
	return &Stop{asked: asked, spent: spent}
}

// errStopping is work the agent was asked to stop before it could finish or judge, which its
// next start does.
var errStopping = errors.New("the agent is stopping; its next start finishes this")

// stopping says whether the agent has been asked to stop. A cleanup that hasn't finished by
// then is left recorded for the next start to finish, rather than judged.
func (e *Engine) stopping() bool { return e.Stop != nil && e.Stop.asked.Err() != nil }

// cleanupContext is for cleanup after work whose context is ctx, which may have ended: it
// outlasts ctx and ends after bound and, once the agent is asked to stop, at the end of the
// stop budget at the latest. Every cleanup draws on the same budget, so however many follow one
// another, the agent stops within it.
func (e *Engine) cleanupContext(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), bound)
	if e.Stop == nil {
		return cleanup, cancel
	}
	// AfterFunc would end a cleanup begun once the budget is spent only in its own goroutine.
	if e.Stop.spent.Err() != nil {
		cancel()
		return cleanup, cancel
	}
	unhook := context.AfterFunc(e.Stop.spent, cancel)
	return cleanup, func() {
		unhook()
		cancel()
	}
}
