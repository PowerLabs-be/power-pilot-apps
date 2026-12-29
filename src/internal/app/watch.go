package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

// view is how the device looked a moment ago.
type view struct {
	at       time.Time       // zero before the first look
	info     supervisor.Info // empty when the Supervisor does not answer
	core     supervisor.Core // the last that is known, like the ones below
	coreUp   bool
	jobs     []supervisor.Job
	tunnel   supervisor.App
	noTunnel string // why there is no tunnel app: "none" or "several"
	check    string // of the way through the tunnel: off, ok, failed or "never worked"
	diskFree float64
}

func (v view) busy() string {
	if len(v.jobs) == 0 {
		return ""
	}
	job := v.jobs[0]
	return strings.TrimSpace(fmt.Sprintf("%s %.0f%% %s", job.Name, job.Progress, job.Stage))
}

// held is true when Core is off on purpose, with hold-core.
func (v view) held() bool { return v.core.Version != "" && !v.core.Boot }

func (a *app) look() view {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.view
}

// watch looks at the device every minute and repairs what the rules say.
func (a *app) watch(ctx context.Context) {
	for {
		beat(&a.watchBeat)
		v, check, err := a.refresh(ctx)
		if problem := fmt.Sprint(err); err != nil && problem != a.problem {
			log.Print(problem)
			a.problem = problem
		}
		if err == nil {
			a.problem = ""
			a.configure(ctx)
			if a.options.Repair {
				a.repair(ctx, v, check)
			}
		}
		if !sleep(ctx, a.Minute) {
			return
		}
	}
}

// configure happens once. What the client changes later stays as he wants it.
func (a *app) configure(ctx context.Context) {
	if a.state.Configured {
		return
	}
	if err := a.Supervisor.KeepRunning(ctx); err != nil {
		log.Printf("can't switch on start on boot, watchdog and updates yet: %v", err)
		return
	}
	a.saveState(func(s *state) { s.Configured = true })
}

// refresh updates the view. The error says that a part of it is old, and then
// nothing may be repaired. The check is empty when it was not time for one.
func (a *app) refresh(ctx context.Context) (view, string, error) {
	v := a.look()
	info, err := a.Supervisor.Info(ctx)
	v.info = info
	if err == nil {
		var core supervisor.Core
		if core, err = a.Supervisor.Core(ctx); err == nil {
			v.core = core
		}
	}
	if err == nil {
		v.jobs, err = a.Supervisor.Running(ctx)
	}
	if err == nil {
		var apps []supervisor.App
		if apps, err = a.Supervisor.Apps(ctx); err == nil {
			v.tunnel, v.noTunnel = findTunnel(apps, a.options.TunnelApp)
		}
	}
	if free, err := a.Supervisor.DiskFree(ctx); err == nil {
		v.diskFree = free
	}
	v.coreUp = answers(ctx, v.core)
	check := a.checkTunnel(ctx)
	if check != "" {
		v.check = check
	}
	v.at = time.Now()

	a.mu.Lock()
	defer a.mu.Unlock()
	a.view = v
	return v, check, err
}

// findTunnel returns the app the client chose, or the only one that looks like
// a tunnel.
func findTunnel(apps []supervisor.App, choice string) (found supervisor.App, missing string) {
	missing = "none"
	for _, app := range tunnelApps(apps, choice) {
		if missing == "" {
			return supervisor.App{}, "several"
		}
		found, missing = app, ""
	}
	return found, missing
}

func tunnelApps(apps []supervisor.App, choice string) []supervisor.App {
	return slices.DeleteFunc(slices.Clone(apps), func(app supervisor.App) bool {
		if choice != "" {
			return app.Slug != choice
		}
		text := strings.ToLower(app.Slug + " " + app.Name)
		return !strings.Contains(text, "newt") && !strings.Contains(text, "pangolin")
	})
}

func coreAddress(core supervisor.Core) string {
	if core.Address == "" || core.Port == 0 {
		return "172.30.32.1:8123" // until the Supervisor told us
	}
	return net.JoinHostPort(core.Address, strconv.Itoa(core.Port))
}

// answers is true with any answer, also an error page: the web server of Core
// runs then.
func answers(ctx context.Context, core supervisor.Core) bool {
	scheme := "http://"
	if core.SSL {
		scheme = "https://"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+coreAddress(core)+"/", nil)
	if err != nil {
		return false
	}
	client := http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			// The certificate is for another name. We send and believe nothing here
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return true
}

// checkTunnel fetches our own page through the tunnel, every five minutes.
func (a *app) checkTunnel(ctx context.Context) string {
	address := a.options.TunnelCheckURL
	if address == "" {
		return "off"
	}
	if time.Now().Before(a.nextCheck) {
		return ""
	}
	a.nextCheck = time.Now().Add(5*a.Minute - a.Minute/2)
	if err := a.fetchOwnID(ctx, address); err != nil {
		log.Printf("check through the tunnel: %v", err)
		if a.state.CheckWorked != address {
			// More likely a wrong address, or a login in front of it, than a broken tunnel
			return "never worked"
		}
		return checkFailed
	}
	a.saveState(func(s *state) { s.CheckWorked = address })
	return checkOK
}

func (a *app) fetchOwnID(ctx context.Context, address string) error {
	client, err := (&internet{roots: a.Roots}).client(address)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 100))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != a.id {
		return errors.New("the answer is not from this device: " + response.Status)
	}
	return nil
}

func (a *app) repair(ctx context.Context, v view, check string) {
	o := observation{
		running:     v.info.State == "running",
		busy:        len(v.jobs) > 0,
		coreUp:      v.coreUp,
		coreManaged: v.core.Boot && v.core.Watchdog,
		tunnel:      v.tunnel.State,
		check:       check,
		internet:    check == checkFailed && (a.calledLately() || internetWorks(ctx)),
	}
	what, why := a.repairs.next(time.Now(), o)
	// Before the repair: if it is a bad one, a restart may not make us forget it
	a.saveState(func(s *state) {
		s.Repairs = a.repairs.memory
		s.Repairs.TunnelRestarts = slices.Clone(s.Repairs.TunnelRestarts)
	})
	if what == "" {
		return
	}
	a.journal.add(entry{Time: time.Now(), What: what, Why: why})
	go func() {
		if err := a.do(context.WithoutCancel(ctx), what, ""); err != nil {
			a.journal.add(entry{Time: time.Now(), What: what, Why: why, Failed: err.Error()})
		}
	}()
}

// do runs a command that changes something. It can take half an hour.
func (a *app) do(ctx context.Context, what, version string) error {
	s := a.Supervisor
	switch what {
	case "restart-tunnel":
		v := a.look()
		if v.noTunnel != "" {
			return errNoTunnel(v.noTunnel)
		}
		return s.RestartApp(ctx, v.tunnel.Slug)
	case "restart-core":
		return s.RestartCore(ctx)
	case "safe-mode":
		return s.SafeMode(ctx)
	case "core-version":
		if err := s.InstallCore(ctx, version); err != nil {
			// After a Core that was broken the Supervisor also says that a good
			// update failed, as it had no version to go back to
			core, again := s.Core(ctx)
			if again != nil || core.Version != version {
				return err
			}
		}
		// When Core did not run, the update only downloaded it
		return s.StartCore(ctx)
	case "hold-core":
		if err := s.CoreOnBoot(ctx, false); err != nil {
			return err
		}
		return s.Reboot(ctx)
	case "release-core":
		if err := s.CoreOnBoot(ctx, true); err != nil {
			return err
		}
		return s.StartCore(ctx)
	case "reboot":
		return s.Reboot(ctx)
	}
	return fmt.Errorf("%s changes nothing", what)
}

func errNoTunnel(why string) error {
	if why == "several" {
		return errors.New("more than one app looks like a tunnel. Fill in tunnel_app in the options of Lifeline")
	}
	return errors.New("no tunnel app found. Fill in tunnel_app in the options of Lifeline when there is one")
}
