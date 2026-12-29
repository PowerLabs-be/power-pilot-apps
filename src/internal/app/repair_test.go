package app

import (
	"strings"
	"testing"
	"time"
)

// device plays minutes on the repair rules with a clock of its own.
type device struct {
	repairs
	now  time.Time
	seen observation
	did  []string // "minute what why"
	at   int
}

func newDevice() *device {
	return &device{
		repairs: repairs{minute: time.Minute},
		now:     time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		seen:    observation{running: true, coreUp: true, coreManaged: true, tunnel: "started", internet: true},
	}
}

func (d *device) minutes(n int) {
	for range n {
		o := d.seen
		if d.at%5 != 0 {
			o.check = "" // the check through the tunnel is every five minutes
		}
		if what, why := d.next(d.now, o); what != "" {
			d.did = append(d.did, strings.Join([]string{time.Duration(d.at * int(time.Minute)).String(), what, why}, " "))
		}
		d.now = d.now.Add(time.Minute)
		d.at++
	}
}

func (d *device) want(t *testing.T, did ...string) {
	t.Helper()
	if strings.Join(d.did, "\n") != strings.Join(did, "\n") {
		t.Errorf("did\n  %s\nand not\n  %s", strings.Join(d.did, "\n  "), strings.Join(did, "\n  "))
	}
}

func TestNothingToRepair(t *testing.T) {
	d := newDevice()
	d.seen.check = checkOK
	d.minutes(3000)
	d.want(t)
}

func TestTunnelInError(t *testing.T) {
	d := newDevice()
	d.seen.tunnel = "error"
	d.minutes(24*60 - 1)
	// After 5 minutes, then with pauses, and three in a day is the most
	d.want(t, "5m0s restart-tunnel tunnel-error", "15m0s restart-tunnel tunnel-error", "1h15m0s restart-tunnel tunnel-error")
	d.minutes(10)
	if len(d.did) != 4 {
		t.Errorf("the next day it may try again, but it did %q", d.did)
	}
}

func TestTunnelThatRepairsItself(t *testing.T) {
	d := newDevice()
	for range 50 {
		d.seen.tunnel = "error"
		d.minutes(4)
		d.seen.tunnel = "started"
		d.minutes(1)
	}
	d.want(t)
}

func TestStoppedTunnelStaysOff(t *testing.T) {
	d := newDevice()
	d.seen.tunnel, d.seen.check = "stopped", checkFailed
	d.minutes(3000)
	d.want(t)
}

func TestTunnelCheck(t *testing.T) {
	d := newDevice()
	d.seen.check = checkFailed
	d.minutes(14)
	d.want(t, "10m0s restart-tunnel tunnel-check")

	d = newDevice()
	d.seen.check, d.seen.internet = checkFailed, false
	d.minutes(3000)
	d.want(t) // nothing wrong with the tunnel app when there is no internet

	d = newDevice()
	for range 50 {
		d.seen.check = checkFailed
		d.minutes(10)
		d.seen.check = checkOK
		d.minutes(5)
	}
	d.want(t)
}

func TestCoreDown(t *testing.T) {
	d := newDevice()
	d.seen.coreUp = false
	d.minutes(5000)
	d.want(t, "30m0s restart-core core-down", "1h0m0s safe-mode core-still-down")
}

func TestCoreDownOnPurposeOrBusy(t *testing.T) {
	for name, change := range map[string]func(*observation){
		"on hold or without watchdog": func(o *observation) { o.coreManaged = false },
		"update or restore":           func(o *observation) { o.busy, o.otherWork = true, true },
		"Supervisor still starting":   func(o *observation) { o.running = false },
	} {
		d := newDevice()
		d.seen.coreUp = false
		change(&d.seen)
		d.minutes(3000)
		if len(d.did) > 0 {
			t.Errorf("%s: did %q", name, d.did)
		}
	}
}

func TestTimeOfAnUpdateDoesNotCount(t *testing.T) {
	d := newDevice()
	d.seen.coreUp, d.seen.busy, d.seen.otherWork = false, true, true
	d.minutes(60)
	d.seen.busy, d.seen.otherWork = false, false
	d.minutes(29)
	d.want(t)
}

func TestCoreThatDiesAgainAndAgain(t *testing.T) {
	d := newDevice()
	for range 100 {
		d.seen.coreUp = false
		d.minutes(40)
		d.seen.coreUp = true
		d.minutes(20)
	}
	// Never up for an hour, so this is one problem: one restart, one safe mode
	d.want(t, "30m0s restart-core core-down", "1h20m0s safe-mode core-still-down")
}

// As seen on a real device with an integration that blocks Core some minutes
// after each start: the Supervisor restarts it, and is busy with that for a while.
func TestCoreThatHangsAfterEachStart(t *testing.T) {
	d := newDevice()
	for range 7 * 24 * 5 {
		d.seen.coreUp = true
		d.minutes(4)
		d.seen.coreUp = false
		d.minutes(4)
		d.seen.busy = true
		d.minutes(4)
		d.seen.busy = false
	}
	d.want(t, "52m0s restart-core core-down", "1h40m0s safe-mode core-still-down")
}

func TestCoreThatIsRestartedOften(t *testing.T) {
	d := newDevice()
	for range 100 {
		d.seen.coreUp = false
		d.minutes(5)
		d.seen.coreUp = true
		d.minutes(7)
	}
	d.want(t)
}

// Core can listen where we can't reach it. The Supervisor can, so a restart works
// but we don't see it. Safe mode would switch things off for nothing.
func TestNoSafeModeForCoreThatRunsOutOfSight(t *testing.T) {
	d := newDevice()
	d.seen.coreUp = false
	d.minutes(31)
	d.seen.coreHidden = true
	d.minutes(1)
	d.seen.coreHidden = false
	d.minutes(3000)
	d.want(t, "30m0s restart-core core-down")
}

func TestSafeModeOnceADay(t *testing.T) {
	d := newDevice()
	for range 5 {
		d.seen.coreUp = false
		d.minutes(120)
		d.seen.coreUp = true
		d.minutes(120)
	}
	safe := 0
	for _, did := range d.did {
		if strings.Contains(did, "safe-mode") {
			safe++
		}
	}
	if safe != 1 || len(d.did) != 6 {
		t.Errorf("did %q", d.did)
	}
}

func TestRestartOfTheDeviceForgetsNothing(t *testing.T) {
	d := newDevice()
	d.seen.coreUp = false
	d.minutes(100)
	d.repairs = repairs{memory: d.memory, minute: time.Minute}
	d.minutes(1000)
	if len(d.did) != 2 {
		t.Errorf("did %q", d.did)
	}
}

func TestClockGoesBack(t *testing.T) {
	d := newDevice()
	d.seen.tunnel = "error"
	d.minutes(100)
	d.now = d.now.AddDate(-1, 0, 0)
	d.repairs = repairs{memory: d.memory, minute: time.Minute}
	d.did, d.at = nil, 0
	d.minutes(24*60 + 10)
	if len(d.did) == 0 {
		t.Error("a day later it still repairs nothing")
	}
}
