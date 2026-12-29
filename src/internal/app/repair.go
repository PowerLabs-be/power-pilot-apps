package app

import (
	"slices"
	"time"
)

// In minutes, but for the numbers of tries
const (
	tunnelErrorTime = 5
	tunnelCheckTime = 10
	tunnelChecks    = 3
	tunnelPerDay    = 3
	// Core is down after so many minutes in an hour. Not in a row: a Core that hangs
	// after each start gets restarted by the Supervisor, and is up for a while
	coreDownTime = 30
	coreWindow   = 60
	// Core counts as repaired after this. Shorter, and a Core that dies again and
	// again would be restarted without end.
	coreStableTime = 60
	day            = 24 * 60
)

// The pause after the first and the second restart of the tunnel app in a day
var tunnelPauses = [tunnelPerDay - 1]int{10, 60}

// observation is what one look at the device found.
type observation struct {
	running     bool   // the Supervisor finished starting, and no backup or restore runs
	busy        bool   // with an update, backup, restart...
	otherWork   bool   // busy with more than a start of Core
	coreUp      bool   // it gives any answer on its port
	coreHidden  bool   // the Supervisor just restarted Core and saw it run, but for us it listens nowhere
	coreManaged bool   // Core should run: its start on boot and watchdog are on
	tunnel      string // state of the tunnel app
	check       string // result of a new check through the tunnel, empty without one
	internet    bool   // only looked at when the check failed
}

const (
	checkOK     = "ok"
	checkFailed = "failed"
)

// The steps to repair Core
const (
	coreRestarted = 1 + iota
	coreGivenUp   // after safe mode, or when a restart can't help
)

// memory is what a restart of the device must not make us forget.
type memory struct {
	TunnelRestarts []time.Time `json:"tunnel_restarts,omitempty"`
	CoreStep       int         `json:"core_step,omitempty"`
	SafeMode       time.Time   `json:"safe_mode,omitzero"`
	Last           string      `json:"last,omitempty"`
	LastAt         time.Time   `json:"last_at,omitzero"`
}

// repairs decides what to repair and when to stop trying. It does nothing itself.
type repairs struct {
	memory
	minute time.Duration

	tunnelError time.Time // since when, like the ones below. Zero when not so
	checkFailed time.Time
	checkFails  int
	coreUp      time.Time
	coreDown    []time.Time // the looks in the last hour that found Core down
}

// next returns the command to repair the device with, and why.
func (r *repairs) next(now time.Time, o observation) (what, why string) {
	r.fixFuture(now)
	what, why = r.core(now, o)
	if what == "" {
		what, why = r.tunnel(now, o)
	}
	if what != "" {
		r.Last, r.LastAt = what, now
	}
	return what, why
}

func (r *repairs) tunnel(now time.Time, o observation) (what, why string) {
	since(&r.tunnelError, now, o.tunnel == "error")
	switch {
	case o.check == checkFailed && o.internet:
		since(&r.checkFailed, now, true)
		r.checkFails++
	case o.check != "":
		r.checkFailed, r.checkFails = time.Time{}, 0
	}
	switch {
	case !o.running || o.busy || !r.tunnelAllowed(now):
		return "", ""
	case r.lasted(r.tunnelError, now, tunnelErrorTime):
		why = "tunnel-error"
	case o.tunnel == "stopped":
		// Somebody may have done that on purpose
		return "", ""
	case r.checkFails >= tunnelChecks && r.lasted(r.checkFailed, now, tunnelCheckTime):
		why = "tunnel-check"
	default:
		return "", ""
	}
	r.TunnelRestarts = append(r.TunnelRestarts, now)
	r.tunnelError, r.checkFailed, r.checkFails = time.Time{}, time.Time{}, 0
	return "restart-tunnel", why
}

func (r *repairs) tunnelAllowed(now time.Time) bool {
	r.TunnelRestarts = slices.DeleteFunc(r.TunnelRestarts, func(t time.Time) bool { return r.lasted(t, now, day) })
	n := len(r.TunnelRestarts)
	return n == 0 || n < tunnelPerDay && r.lasted(r.TunnelRestarts[n-1], now, tunnelPauses[n-1])
}

func (r *repairs) core(now time.Time, o observation) (what, why string) {
	since(&r.coreUp, now, o.coreUp)
	if r.lasted(r.coreUp, now, coreStableTime) {
		r.CoreStep = 0
	}
	if o.coreHidden {
		r.CoreStep = coreGivenUp
	}
	r.coreDown = slices.DeleteFunc(r.coreDown, func(t time.Time) bool { return r.lasted(t, now, coreWindow) })
	// An update or a restore has a Core that is down for a while
	if o.coreUp || !o.running || !o.coreManaged || o.otherWork {
		return "", ""
	}
	r.coreDown = append(r.coreDown, now)
	if o.busy || len(r.coreDown) <= coreDownTime {
		return "", ""
	}
	switch {
	case r.CoreStep == 0:
		r.CoreStep, r.coreDown = coreRestarted, []time.Time{now}
		return "restart-core", "core-down"
	case r.CoreStep == coreRestarted && (r.SafeMode.IsZero() || r.lasted(r.SafeMode, now, day)):
		r.CoreStep, r.coreDown, r.SafeMode = coreGivenUp, []time.Time{now}, now
		return "safe-mode", "core-still-down"
	}
	return "", ""
}

// fixFuture handles a clock that went back. Without this a time in the future
// would block a repair until the clock is there again.
func (r *repairs) fixFuture(now time.Time) {
	for i, t := range r.TunnelRestarts {
		if t.After(now) {
			r.TunnelRestarts[i] = now
		}
	}
	if r.SafeMode.After(now) {
		r.SafeMode = now
	}
	if r.LastAt.After(now) {
		r.LastAt = now
	}
}

// since remembers when something started to be so.
func since(start *time.Time, now time.Time, so bool) {
	if !so {
		*start = time.Time{}
	} else if start.IsZero() {
		*start = now
	}
}

func (r *repairs) lasted(start, now time.Time, minutes int) bool {
	return !start.IsZero() && now.Sub(start) >= time.Duration(minutes)*r.minute
}
