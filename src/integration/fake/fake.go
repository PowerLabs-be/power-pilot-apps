// Package fake is a Supervisor and a Core for the tests. Its answers and its
// refusals are those of Supervisor 2026.12.4.
package fake

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Secret is in the options of the tunnel app, and in its log like some real ones
// do.
const Secret = "s3cr3t-of-the-tunnel-app"

type Supervisor struct {
	mu       sync.Mutex
	state    string
	version  string
	boot     bool
	watchdog bool
	job      string
	tunnel   string
	calls    []string
	accesses int // lines in the log about apps that called us
	core     *http.Server
	coreAddr string
	hidden   bool   // Core runs, but where only the Supervisor can reach it
	gateway  string // where we say that Core is, when that is not where it listens
	gone     bool   // the container of Core
	backups  []m
	options  m // of Lifeline, as they are now
}

// New starts with a device where all is well. Core listens on this address.
func New(coreAddr string) (*Supervisor, error) {
	s := &Supervisor{state: "running", version: "2026.12.3", boot: true, watchdog: true, tunnel: "started", coreAddr: coreAddr, accesses: 100, options: m{}}
	s.backups = []m{
		backup("old", "2026-12-01T03:00:00.000000+00:00", true, ".local"),
		backup("app", "2026-12-28T03:00:00.000000+00:00", false, ".local"),
		backup("new", "2026-12-27T03:00:00.000000+00:00", true, ".local", "nas"),
		backup("nas", "2026-11-01T03:00:00.000000+00:00", true, "nas"),
	}
	return s, s.startCore()
}

func backup(slug, date string, core bool, locations ...string) m {
	sizes := m{}
	for _, location := range locations {
		sizes[location] = m{"protected": false, "size_bytes": 1500000000}
	}
	return m{"slug": slug, "name": slug, "date": date, "type": "partial", "content": m{"homeassistant": core}, "location_attributes": sizes}
}

func (s *Supervisor) startCore() error {
	if s.core != nil || s.hidden {
		return nil
	}
	l, err := net.Listen("tcp", s.coreAddr)
	if err != nil {
		return err
	}
	s.coreAddr = l.Addr().String()
	s.core = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "<h1>this is Core</h1>")
	})}
	go s.core.Serve(l)
	return nil
}

func (s *Supervisor) stopCore() {
	if s.core != nil {
		s.core.Close()
		s.core = nil
	}
}

// Set changes one thing, as in "tunnel", "error".
func (s *Supervisor) Set(what, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch what {
	case "state":
		s.state = value
	case "job":
		s.job = value
	case "tunnel":
		s.tunnel = value
	case "gateway":
		s.gateway = value
	case "access":
		s.options = map[string]m{"on": {"remote_access": true}, "off": {"remote_access": false}, "unknown": {}}[value]
	case "container":
		s.gone = value == "gone"
	case "core":
		s.hidden = value == "hidden"
		if value != "up" {
			s.stopCore()
		} else if err := s.startCore(); err != nil {
			panic(err)
		}
	default:
		panic("nothing to set: " + what)
	}
}

// Calls returns what changed something, like "/core/restart {}".
func (s *Supervisor) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *Supervisor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/test/set":
		s.Set(r.FormValue("what"), r.FormValue("value"))
	case r.URL.Path == "/test/calls":
		json.NewEncoder(w).Encode(s.Calls())
	case r.Method == http.MethodPost || r.Method == http.MethodDelete:
		s.change(w, r)
	default:
		s.get(w, r)
	}
}

func ok(w http.ResponseWriter, data any) {
	if data == nil {
		data = struct{}{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"result": "ok", "data": data})
}

func refuse(w http.ResponseWriter, status int, key, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"result": "error", "message": message, "error_key": key})
}

type m = map[string]any

func (s *Supervisor) get(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	host, port, _ := net.SplitHostPort(s.coreAddr)
	s.accesses++
	tunnel := m{"slug": "abc_newt", "name": "Newt", "version": "1.23.0", "state": s.tunnel}
	lifeline := m{"slug": "xyz_lifeline", "name": "Power Pilot Lifeline", "version": "1", "state": "started"}
	switch r.URL.Path {
	case "/info":
		ok(w, m{"supervisor": "2026.12.4", "homeassistant": s.version, "hassos": "19.0", "machine": "green",
			"state": s.state, "docker": "28", "channel": "stable", "supported": true, "hostname": "familie-peeters"})
	case "/core/info":
		var p int
		fmt.Sscan(port, &p)
		ok(w, m{"version": s.version, "version_latest": "2026.12.4", "boot": s.boot, "watchdog": s.watchdog,
			"ip_address": cmp.Or(s.gateway, host), "port": p, "ssl": false})
	case "/jobs/info":
		jobs := []m{{"name": "backup_manager_full_backup", "progress": 100, "stage": nil, "done": true, "child_jobs": []m{}}}
		if s.job != "" {
			jobs = append(jobs, m{"name": s.job, "progress": 40, "stage": "installing", "done": false, "child_jobs": []m{}})
		}
		ok(w, m{"ignore_conditions": []string{}, "jobs": jobs})
	case "/addons":
		ok(w, m{"addons": []m{tunnel, lifeline}})
	case "/addons/abc_newt/info":
		tunnel["boot"], tunnel["watchdog"] = "auto", false
		tunnel["options"] = m{"endpoint": "https://tunnel.example.org", "id": "short", "nested": []m{{"secret": Secret}}}
		ok(w, tunnel)
	case "/addons/self/info", "/addons/xyz_lifeline/info":
		lifeline["boot"], lifeline["watchdog"], lifeline["options"] = "auto", true, s.options
		ok(w, lifeline)
	case "/host/info":
		ok(w, m{"disk_free": 21.5, "disk_total": 28.0, "operating_system": "Power Pilot OS 19.0", "kernel": "6.12",
			"dt_synchronized": true, "dt_utc": time.Now().UTC().Format(time.RFC3339)})
	case "/network/info":
		ok(w, m{"host_internet": true, "supervisor_internet": true, "interfaces": []m{{"interface": "end0", "type": "ethernet",
			"enabled": true, "connected": true, "ipv4": m{"method": "auto", "address": []string{"127.0.0.1/8"}}, "ipv6": nil, "wifi": nil}}})
	case "/resolution/info":
		ok(w, m{"unsupported": []string{}, "unhealthy": []string{}, "suggestions": []m{}, "issues": []m{{"type": "no_current_backup", "context": "system"}}})
	case "/backups":
		ok(w, m{"backups": s.backups})
	case "/supervisor/logs":
		log := []string{"a line of /supervisor/logs"}
		for range s.accesses {
			log = append(log, "2026-12-29 18:18:19.005+01:00 INFO (MainThread) [supervisor.api.middleware.security] /core/info access from xyz_lifeline")
		}
		lines, _ := strconv.Atoi(r.FormValue("lines"))
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintln(w, strings.Join(log[max(0, len(log)-lines):], "\n"))
	case "/core/logs", "/host/logs", "/addons/abc_newt/logs":
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "a line of %s\nnewt --secret %s\ntoken: from-secrets-yaml\n\x1b]0;title\x07end\n", r.URL.Path, Secret)
	default:
		refuse(w, http.StatusNotFound, "", "not here: "+r.URL.Path)
	}
}

// What the real one accepts in the body. Anything else is an error there too.
var fields = map[string][]string{
	"/core/restart":            {"safe_mode", "force"},
	"/core/rebuild":            {"safe_mode", "force"},
	"/core/update":             {"version", "backup", "background"},
	"/core/options":            {"boot", "watchdog"},
	"/core/start":              {},
	"/host/reboot":             {"force"},
	"/addons/self/options":     {"boot", "watchdog", "auto_update"},
	"/addons/abc_newt/restart": {},
	"/backups/old":             {"location"},
	"/backups/app":             {"location"},
}

func (s *Supervisor) change(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	body := m{}
	json.Unmarshal(raw, &body)
	allowed, known := fields[r.URL.Path]
	if !known {
		refuse(w, http.StatusForbidden, "", "403: Forbidden")
		return
	}
	for name := range body {
		if !slices.Contains(allowed, name) {
			refuse(w, http.StatusBadRequest, "", "extra keys not allowed @ data['"+name+"']")
			return
		}
	}
	s.calls = append(s.calls, strings.TrimSpace(r.URL.Path+" "+string(raw)))

	needsRunning := r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/options") && r.URL.Path != "/host/reboot"
	switch {
	case needsRunning && s.state != "running":
		refuse(w, http.StatusServiceUnavailable, "system_not_ready_error", "Supervisor is not ready to perform this operation, please try again later")
		return
	case needsRunning && strings.HasPrefix(r.URL.Path, "/core") && s.job != "":
		refuse(w, http.StatusBadRequest, "", "Another job is running for job group home_assistant_core")
		return
	}
	switch r.URL.Path {
	case "/backups/old", "/backups/app":
		s.backups = slices.DeleteFunc(s.backups, func(b m) bool { return "/backups/"+b["slug"].(string) == r.URL.Path })
	case "/core/options":
		if boot, given := body["boot"].(bool); given {
			s.boot = boot
		}
	case "/core/restart", "/core/rebuild", "/core/start":
		if s.gone && r.URL.Path == "/core/restart" {
			refuse(w, http.StatusBadRequest, "", "Container homeassistant not found for restarting")
			return
		}
		s.gone = false
		if err := s.startCore(); err != nil {
			panic(err)
		}
	case "/core/update":
		if body["version"] == "2026.12.1" {
			break // does not start, and the Supervisor puts the old one back without a word
		}
		if body["version"] != "2026.12.2" && body["version"] != "2026.12.4" {
			refuse(w, http.StatusBadRequest, "homeassistant_update_image_error", fmt.Sprintf("Downloading Home Assistant version %v failed", body["version"]))
			return
		}
		s.version = body["version"].(string)
	case "/addons/abc_newt/restart":
		s.tunnel = "started"
	}
	ok(w, nil)
}
