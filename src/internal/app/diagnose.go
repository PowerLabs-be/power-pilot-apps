package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

const (
	diagnoseLines = 80
	secretLength  = 8 // shorter options are words like "info"
	hidden        = "***"
)

// diagnose collects what helps to find a problem. A part that fails says so, the
// rest still comes.
func (a *app) diagnose(ctx context.Context, out io.Writer) {
	apps, appsErr := a.Supervisor.Apps(ctx)
	secrets, secretsErr := a.tunnelSecrets(ctx, apps)
	hide := hider(secrets)
	section := func(name string, err error, text string) {
		if err != nil {
			text = "failed: " + err.Error()
		}
		fmt.Fprintf(out, "\n== %s ==\n%s\n", name, strings.TrimSpace(clean(hide(text))))
	}

	a.status(out)
	section("Service", nil, fmt.Sprintf("last call that worked, how long ago: %s\ncertificate only right on a later date: %t",
		ago(a.lastCall().worked), a.internet.dateSkipped.Load()))
	info, err := a.Supervisor.Facts(ctx, "/info")
	section("System", err, facts(info, "state", "supervisor", "homeassistant", "hassos", "docker", "machine", "channel", "supported"))
	core, err := a.Supervisor.Facts(ctx, "/core/info")
	section("Core", err, facts(core, "version", "version_latest", "boot", "watchdog", "port", "ssl"))
	host, err := a.Supervisor.Facts(ctx, "/host/info")
	section("Host", err, facts(host, "operating_system", "kernel", "disk_free", "disk_total", "dt_utc", "dt_synchronized"))
	resolution, err := a.Supervisor.Facts(ctx, "/resolution/info")
	section("Problems the Supervisor sees", err, facts(resolution, "unhealthy", "unsupported", "issues"))
	network, err := a.Supervisor.Facts(ctx, "/network/info")
	section("Network", err, facts(network, "host_internet", "supervisor_internet")+interfaces(network))
	backups, err := a.Supervisor.Backups(ctx)
	section("Backups on the device", err, describeBackups(backups))
	section("Apps", appsErr, a.describeApps(ctx, apps))
	for _, name := range []string{"/core", "/supervisor", "/host"} {
		lines := diagnoseLines
		if name == "/supervisor" {
			lines = 2000 // lastLines leaves most of them out
		}
		text, err := a.Supervisor.Log(ctx, name, lines)
		section("Log of "+name, err, lastLines(text))
	}
	for _, app := range tunnelApps(apps, a.options.TunnelApp) {
		text, err := a.Supervisor.Log(ctx, "/addons/"+app.Slug, diagnoseLines)
		if secretsErr != nil {
			err = fmt.Errorf("left out, as it is not known what to hide in it: %w", secretsErr)
		}
		section("Log of "+app.Name, err, text)
	}
}

// lastLines leaves out that an app called the Supervisor. We do that ourselves
// every minute, and soon the log would show nothing else.
func lastLines(log string) string {
	lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(log), "\n"), func(line string) bool {
		return strings.Contains(line, "[supervisor.api.middleware.security]") && strings.Contains(line, " access from ")
	})
	return strings.Join(lines[max(0, len(lines)-diagnoseLines):], "\n")
}

// tunnelSecrets returns the options of the tunnel app that could be a secret.
func (a *app) tunnelSecrets(ctx context.Context, apps []supervisor.App) ([]string, error) {
	var secrets []string
	for _, app := range tunnelApps(apps, a.options.TunnelApp) {
		app, err := a.Supervisor.App(ctx, app.Slug)
		if err != nil {
			return nil, err
		}
		secrets = append(secrets, texts(app.Options)...)
	}
	return secrets, nil
}

// texts finds all long texts in an option, also in lists and groups.
func texts(option any) (found []string) {
	switch o := option.(type) {
	case string:
		if o = strings.TrimSpace(o); len(o) >= secretLength {
			found = append(found, o)
		}
	case []any:
		for _, item := range o {
			found = append(found, texts(item)...)
		}
	case map[string]any:
		for _, item := range o {
			found = append(found, texts(item)...)
		}
	}
	return found
}

// secretWords finds secrets that are not in those options, like the ones from
// secrets.yaml or of another app.
var secretWords = regexp.MustCompile(`(?i)((?:secret|token|password|api[_-]?key|bearer)["']?(?:[ \t]*[:=][ \t]*|[ \t]+)["']?)[^\s"',]{8,}`)

// urlPassword finds the one in scheme://user:password@host.
var urlPassword = regexp.MustCompile(`(://[^\s:/@]*:)[^\s/@]+@`)

// hider hides these secrets, and whatever looks like one.
func hider(secrets []string) func(string) string {
	// The longest first, as one can be a part of another
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, secret := range secrets {
		pairs = append(pairs, secret, hidden)
	}
	known := strings.NewReplacer(pairs...)
	return func(text string) string {
		text = urlPassword.ReplaceAllString(known.Replace(text), "${1}"+hidden+"@")
		return secretWords.ReplaceAllString(text, "${1}"+hidden)
	}
}

// describeApps lists what the tunnel and we ourselves depend on: does an app run,
// and does it come back.
func (a *app) describeApps(ctx context.Context, apps []supervisor.App) string {
	var b strings.Builder
	for _, app := range apps {
		more := "start on boot and watchdog unknown"
		if full, err := a.Supervisor.App(ctx, app.Slug); err == nil {
			more = fmt.Sprintf("boot %s, watchdog %t", full.Boot, full.Watchdog)
		}
		fmt.Fprintf(&b, "%-10s %s (%s) %s, %s\n", app.State, app.Name, app.Slug, app.Version, more)
	}
	return b.String()
}

func describeBackups(backups []supervisor.Backup) string {
	var total float64
	for _, backup := range backups {
		total += backup.Size()
	}
	return fmt.Sprintf("%d, together %.1f GB", len(backups), total)
}

// facts prints some fields of an answer of the Supervisor.
func facts(answer map[string]any, names ...string) string {
	var b strings.Builder
	for _, name := range names {
		value, _ := json.Marshal(answer[name])
		fmt.Fprintf(&b, "%-20s %s\n", name, value)
	}
	return b.String()
}

// interfaces leaves out the ones that are off, and what is of no use to us.
func interfaces(network map[string]any) string {
	var b strings.Builder
	list, _ := network["interfaces"].([]any)
	for _, item := range list {
		if i, _ := item.(map[string]any); i["enabled"] == true {
			b.WriteString("\n" + facts(i, "interface", "type", "connected", "ipv4", "ipv6", "wifi"))
		}
	}
	return b.String()
}
