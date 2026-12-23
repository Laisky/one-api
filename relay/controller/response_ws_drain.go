package controller

import (
	"time"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/graceful"
)

// responseWSDrainLimit is the longest a Responses WebSocket keeps reading the
// provider for turns whose caller has left. Tests shorten it.
var responseWSDrainLimit = 10 * time.Minute

// responseWSDrainStop is closed as soon as the gateway starts to shut down. From then
// on a Responses WebSocket takes no new turn and closes with its last open one.
var responseWSDrainStop = graceful.Draining()

// responseWSDrainGrace returns how long open turns may run after that. Tests replace
// it.
var responseWSDrainGrace = responseWSShutdownGrace

const (
	// minShutdownReserve and maxShutdownReserve bound the part of the shutdown budget
	// that open turns leave to their settlement and to the shutdown steps that follow.
	minShutdownReserve = 5 * time.Second
	maxShutdownReserve = 30 * time.Second
)

// responseWSShutdownGrace derives the time open turns have from the budget of the
// whole shutdown, which starts at the same moment. Returns: the budget less a tenth
// of it within the bounds of the reserve, and at least half of the budget.
func responseWSShutdownGrace() time.Duration {
	budget := time.Duration(config.ShutdownTimeoutSec) * time.Second
	reserve := min(max(budget/10, minShutdownReserve), maxShutdownReserve)
	return budget - min(reserve, budget/2)
}
