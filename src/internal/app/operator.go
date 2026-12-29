package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/command"
)

// Forward only knows two names: "core" is the web interface of Core and "page"
// is the page of Lifeline. The port does not matter.
func (a *app) Forward(ctx context.Context, operator, host string, _ uint32) (io.ReadWriteCloser, error) {
	address := a.Web
	switch host {
	case "core":
		v := a.look()
		address = cmp.Or(v.coreAt, coreAddress(v.core))
		a.noteWeb(operator)
	case "page":
		if _, port, _ := net.SplitHostPort(address); port != "" {
			address = "127.0.0.1:" + port
		}
	default:
		return nil, errors.New("only core and page can be opened")
	}
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", address)
}

// noteWeb writes in the log that somebody uses the web interface, once an hour:
// a browser opens many connections.
func (a *app) noteWeb(operator string) {
	a.mu.Lock()
	seen := time.Since(a.webNoted[operator]) < time.Hour
	if !seen {
		a.webNoted[operator] = time.Now()
	}
	a.mu.Unlock()
	if !seen {
		a.journal.add(entry{Time: time.Now(), What: "web", By: operator})
	}
}

// Command runs a command of an operator until it is done, also when the
// connection is gone: restart-tunnel can cut its own.
func (a *app) Command(operator, line string, out io.Writer) uint32 {
	c, err := command.Parse(line)
	if err != nil {
		fmt.Fprintln(out, err)
		return 1
	}
	if c.Name == "help" {
		fmt.Fprint(out, command.Help())
		return 0
	}
	e := entry{Time: time.Now(), What: c.Name, Detail: c.Version, By: operator}
	a.journal.add(e)

	ctx := context.Background()
	switch c.Name {
	case "status":
		a.status(out)
		return 0
	case "diagnose":
		a.diagnose(ctx, out)
		return 0
	case "log":
		for _, e := range a.journal.newest() {
			fmt.Fprintln(out, e.Time.Format(time.DateTime), clean(e.String()))
		}
		return 0
	}

	fmt.Fprintf(out, "%s started. It goes on when this connection stops, look with status then.\n", c.Name)
	if c.Name == "core-version" {
		fmt.Fprintln(out, "The Supervisor only installs a version that exists for this machine. There is no backup first.")
	}
	if err := a.follow(ctx, out, func() error { return a.do(ctx, c.Name, c.Version) }); err != nil {
		e.Time, e.Failed = time.Now(), err.Error()
		a.journal.add(e)
		fmt.Fprintf(out, "Failed: %s.\n", clean(strings.TrimSuffix(err.Error(), ".")))
		return 1
	}
	fmt.Fprintln(out, "Done.")
	return 0
}

// follow says every half minute what the Supervisor is doing while we wait.
func (a *app) follow(ctx context.Context, out io.Writer, work func() error) error {
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- work() }()
	for {
		select {
		case err := <-done:
			return err
		case <-time.After(a.Minute / 2):
			doing := "no answer from the Supervisor"
			if jobs, err := a.Supervisor.Running(ctx); err == nil {
				doing = view{jobs: jobs}.busy()
			}
			fmt.Fprintf(out, "  %s  %s\n", ago(start), clean(doing))
		}
	}
}

// status is what fits on a screen.
func (a *app) status(out io.Writer) {
	v, call := a.look(), a.lastCall()
	line := func(name, format string, args ...any) {
		fmt.Fprintf(out, "%-14s %s\n", name, clean(fmt.Sprintf(format, args...)))
	}
	line("Device", "%s  %s", a.id, v.info.Machine)
	line("Lifeline", "%s, repair %s, phone home %s", a.Version, onOff(a.options.Repair), onOff(a.options.PhoneHome))
	if v.at.IsZero() {
		line("", "just started, try again in a minute")
		return
	}
	state := v.info.State
	if state == "" {
		state = "DOES NOT ANSWER"
	}
	line("Supervisor", "%s  %s", v.info.Supervisor, state)
	if busy := v.busy(); busy != "" {
		line("", "busy with %s", busy)
	}
	up := "answers"
	if !v.coreUp {
		up = "DOES NOT ANSWER"
	}
	line("Core", "%s  %s", v.core.Version, up)
	if a.inSafeMode() {
		line("", "in safe mode, custom integrations are off until it restarts")
	}
	if v.held() {
		line("", "is on hold, release-core starts it")
	} else if !v.core.Watchdog {
		line("", "its watchdog is off, so nothing restarts it")
	}
	line("OS", "%s", v.info.OS)
	if v.noTunnel != "" {
		line("Tunnel", "%v", errNoTunnel(v.noTunnel))
	} else {
		line("Tunnel", "%s %s  %s, check %s", v.tunnel.Name, v.tunnel.Version, v.tunnel.State, v.check)
	}
	line("Disk", "%.1f GB free", v.diskFree)
	switch {
	case call.at.IsZero():
		line("Service", "not called yet")
	case call.err != nil:
		line("Service", "FAILED %s ago: %v", ago(call.at), call.err)
	default:
		line("Service", "called %s ago", ago(call.at))
	}
	a.mu.Lock()
	repairs := a.state.Repairs
	a.mu.Unlock()
	if repairs.Last != "" {
		line("Last repair", "%s, %s ago", repairs.Last, ago(repairs.LastAt))
	}
	line("Looked", "%s ago", ago(v.at))
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return time.Since(t).Round(time.Second).String()
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "OFF"
}

// clean takes out what could control the screen of the operator.
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (r < ' ' || r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, text)
}
