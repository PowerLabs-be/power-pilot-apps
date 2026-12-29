// Package integration runs a device, the service and the operator tool with the
// real ssh program. The Supervisor and Core are fake.
package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/integration/fake"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/app"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/relay"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

// minute of the devices in these tests
const minute = 200 * time.Millisecond

var tool string // the operator tool

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	dir, err := os.MkdirTemp("", "lifeline")
	if err != nil {
		panic(err)
	}
	tool = filepath.Join(dir, "lifeline")
	if out, err := exec.Command("go", "build", "-o", tool, "../cmd/lifeline").CombinedOutput(); err != nil {
		panic(string(out))
	}
	// Nothing here may touch the keys or the agent of who runs the test
	os.Unsetenv("SSH_AUTH_SOCK")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// world is one service with one device and one operator.
type world struct {
	t          *testing.T
	service    string // address
	serviceKey string // fingerprint
	supervisor *fake.Supervisor
	device     *device
	trust      string // folder
	key        string // file of an operator
}

type device struct {
	id   string
	ssh  string // address, like the next one
	web  string
	data string
	stop func()
}

func newWorld(t *testing.T, options map[string]any) *world {
	w := &world{t: t, trust: t.TempDir(), service: "http://" + freeAddress(t)}
	var operator string
	w.key, operator = newOperator(t)
	w.write(filepath.Join(w.trust, "operators"), operator+" kristof\n")
	// The first address does not answer, so every call here also tests the fallback
	w.write(filepath.Join(w.trust, "servers"), "http://"+freeAddress(t)+"\n"+w.service+"\n")
	w.startService()

	var err error
	if w.supervisor, err = fake.New("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	w.device = w.startDevice(t.TempDir(), options)
	return w
}

func (w *world) write(file, text string) {
	w.t.Helper()
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) startService() {
	data := w.t.TempDir()
	w.run(func(ctx context.Context) error {
		return relay.Run(ctx, relay.Config{Data: data, Trust: w.trust, Listen: strings.TrimPrefix(w.service, "http://")})
	})
	w.wait("the service", func() bool { return get(w.service+"/health") == "ok\n" })
	raw, err := os.ReadFile(filepath.Join(data, "host_key"))
	if err != nil {
		w.t.Fatal(err)
	}
	key, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		w.t.Fatal(err)
	}
	w.serviceKey = ssh.FingerprintSHA256(key.PublicKey())
}

func (w *world) startDevice(data string, options map[string]any) *device {
	all := map[string]any{"repair": true, "phone_home": true, "remote_access": true, "tunnel_app": "", "tunnel_check_url": ""}
	for name, value := range options {
		all[name] = value
	}
	text, _ := json.Marshal(all)
	w.write(filepath.Join(data, "options.json"), string(text))

	// Not in TempDir: the path of a socket can't be long
	dir, err := os.MkdirTemp("/tmp", "lifeline")
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "supervisor.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		w.t.Fatal(err)
	}
	server := &http.Server{Handler: w.supervisor}
	go server.Serve(listener)
	w.t.Cleanup(func() { server.Close() })

	d := &device{ssh: freeAddress(w.t), web: freeAddress(w.t), data: data}
	d.stop = w.run(func(ctx context.Context) error {
		return app.Run(ctx, app.Config{Data: data, Trust: w.trust, Version: "1.0.0", SSH: d.ssh, Web: d.web,
			Supervisor: supervisor.New(socket, ""), Minute: minute})
	})
	w.wait("the device", func() bool { return get("http://"+d.web+"/status.json") != "" })
	d.id = w.status(d).ID
	return d
}

// run starts something that has to end well when the test ends.
func (w *world) run(work func(context.Context) error) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- work(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				w.t.Error(err)
			}
		case <-time.After(5 * time.Second):
			w.t.Error("does not stop")
		}
	}
	w.t.Cleanup(stop)
	return stop
}

func (w *world) wait(what string, done func() bool) {
	w.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}
	w.t.Fatalf("waited too long for %s", what)
}

type status struct {
	ID          string   `json:"id"`
	Problems    []string `json:"problems"`
	Repairing   map[string]string
	Starting    bool   `json:"starting"`
	Access      bool   `json:"remote_access"`
	LastMessage string `json:"last_message"`
	Failed      bool   `json:"last_message_failed"`
	Log         []struct{ What, By, Why, Failed, Detail string }
}

func (w *world) status(d *device) (s status) {
	json.Unmarshal([]byte(get("http://"+d.web+"/status.json")), &s)
	return s
}

func get(address string) string {
	response, err := http.Get(address)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		return ""
	}
	return string(body)
}

func freeAddress(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func newOperator(t *testing.T) (file, public string) {
	_, key, _ := ed25519.GenerateKey(nil)
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, _ := ssh.NewSignerFromKey(key)
	return file, message.AuthorizedKey(signer.PublicKey())
}

// operator is somebody with the tool on his own computer.
type operator struct {
	w      *world
	config string
}

func (w *world) operator(key string) *operator {
	w.t.Helper()
	o := &operator{w, w.t.TempDir()}
	if out, err := o.tool("setup", w.service, w.serviceKey, "--key", key, "--agent", "none"); err != nil {
		w.t.Fatalf("setup: %v\n%s", err, out)
	}
	return o
}

func (o *operator) tool(args ...string) (string, error) {
	return o.command(nil, tool, args...)
}

func (o *operator) command(stdin io.Reader, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LIFELINE_CONFIG="+o.config)
	cmd.Stdin = stdin
	cmd.WaitDelay = time.Second // a proxy can keep the output open
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ssh is the ssh program without our tool.
func (o *operator) ssh(args ...string) (string, error) {
	return o.command(nil, "ssh", append([]string{"-F", filepath.Join(o.config, "ssh_config")}, args...)...)
}

func (o *operator) add(name string, d *device) {
	o.w.t.Helper()
	o.w.wait("the first call", func() bool { s := o.w.status(d); return s.LastMessage != "" && !s.Failed })
	if out, err := o.tool("add", name, strings.ToLower(d.id)); err != nil {
		o.w.t.Fatalf("add: %v\n%s", err, out)
	}
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("no %q in\n%s", part, text)
		}
	}
}

func TestThroughTheService(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)

	w.wait("the first call", func() bool { return w.status(w.device).LastMessage != "" })
	out, err := o.tool("list")
	if err != nil {
		t.Fatal(err, out)
	}
	contains(t, out, "(new)", w.device.id, "2026.12.3")
	o.add("jan", w.device)

	out, err = o.tool("run", "jan", "status")
	if err != nil {
		t.Fatal(err, out)
	}
	contains(t, out, w.device.id, "Connected", "2026.12.4  running", "Newt 1.23.0  started")

	// Just ssh works too
	if out, err := o.ssh("jan", "help"); err != nil || !strings.Contains(out, "restart-tunnel") {
		t.Errorf("%v\n%s", err, out)
	}

	out, err = o.tool("run", "jan", "diagnose")
	if err != nil {
		t.Fatal(err, out)
	}
	contains(t, out, "no_current_backup", "127.0.0.1/8", "3, together 4.5 GB", "a line of /supervisor/logs", "a line of /core/logs", "a line of /addons/abc_newt/logs", "boot auto, watchdog false")
	// In the logs of Core, the host and the tunnel app
	if strings.Count(out, "newt --secret ***") != 3 || strings.Count(out, "token: ***") != 3 {
		t.Errorf("did not hide the secrets in all logs:\n%s", out)
	}
	out = strings.Replace(out, "\a", "", 1) // our own bell, when the device connected
	if strings.Contains(out, fake.Secret) || strings.Contains(out, "from-secrets-yaml") || strings.ContainsAny(out, "\x1b\x07") {
		t.Errorf("shows a secret or controls the screen:\n%s", out)
	}
	out, _ = o.tool("run", "jan", "log")
	contains(t, out, "diagnose", "by kristof")
}

func TestThroughTheTunnel(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]any{"phone_home": false})
	o := w.operator(w.key)
	if out, err := o.tool("add", "jan", w.device.id, "--via", w.device.ssh); err != nil {
		t.Fatal(err, out)
	}
	out, err := o.tool("run", "jan", "status", "--via", w.device.ssh)
	if err != nil {
		t.Fatal(err, out)
	}
	contains(t, out, w.device.id, "phone home OFF")
	if w.status(w.device).LastMessage != "" {
		t.Error("sent a message with that switched off")
	}
}

func TestCommands(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	via := []string{"--via", w.device.ssh}
	run := func(args ...string) (string, error) {
		return o.command(strings.NewReader("y\n"), tool, append(append([]string{"run", "jan"}, args...), via...)...)
	}
	last := func() string { calls := w.supervisor.Calls(); return calls[len(calls)-1] }

	if calls := w.supervisor.Calls(); !slices.Equal(calls, []string{`/addons/self/options {"auto_update":true,"boot":"auto","watchdog":true}`}) {
		t.Errorf("at the first start: %q", calls)
	}
	for _, test := range []struct{ line, call string }{
		{"restart-tunnel", "/addons/abc_newt/restart"},
		{"restart-core", "/core/restart {}"},
		{"safe-mode", `/core/rebuild {"safe_mode":true}`},
		{"release-core", "/core/start"},
		{"hold-core", "/host/reboot {}"},
		{"reboot", "/host/reboot {}"},
		{"delete-backups", `/backups/old {"location":[".local"]}`},
	} {
		out, err := run(test.line)
		if err != nil || last() != test.call {
			t.Errorf("%s: %v, called %s\n%s", test.line, err, last(), out)
		}
	}
	w.supervisor.Set("container", "gone")
	if out, err := run("restart-core"); err != nil || last() != "/core/start" {
		t.Errorf("without a container: %v, called %s\n%s", err, last(), out)
	}
	if calls := w.supervisor.Calls(); !slices.Contains(calls, `/core/options {"boot":false}`) || !slices.Contains(calls, `/core/options {"boot":true}`) {
		t.Errorf("hold and release: %q", calls)
	}
	if out, err := run("core-version", "2026.12.4"); err != nil || !slices.Contains(w.supervisor.Calls(), `/core/update {"backup":false,"version":"2026.12.4"}`) || last() != "/core/start" {
		t.Errorf("core-version: %v\n%s", err, out)
	}
	out, err := run("core-version", "2026.11.1")
	if err == nil {
		t.Error("installed a version that does not exist")
	}
	contains(t, out, "Downloading Home Assistant version 2026.11.1 failed")
	out, err = run("core-version", "2026.12.1")
	if err == nil {
		t.Error("says that a version runs that did not start")
	}
	contains(t, out, "2026.12.1 did not start, so the Supervisor put 2026.12.4 back")
	// The newest with Core in it, "new", stays, and the copies on the NAS too
	if calls := w.supervisor.Calls(); !slices.Contains(calls, `/backups/app {"location":[".local"]}`) {
		t.Errorf("did not delete the backup of an app: %q", calls)
	}
	if out, err := run("delete-backups"); err == nil || !strings.Contains(out, "no older backup") {
		t.Errorf("deleted again: %v\n%s", err, out)
	}

	// Saying no, and going around the tool
	before := len(w.supervisor.Calls())
	if out, err := o.command(strings.NewReader("\n"), tool, append([]string{"run", "jan", "reboot"}, via...)...); err == nil {
		t.Errorf("went on without a yes:\n%s", out)
	}
	direct := []string{"-o", "ProxyCommand=none", "-o", "HostName=127.0.0.1", "-o", "Port=" + w.device.ssh[strings.LastIndex(w.device.ssh, ":")+1:], "jan"}
	for _, line := range []string{"reboot", "sh", "status; reboot --yes", "cat /data/identity", "status\nreboot --yes"} {
		if out, err := o.ssh(append(direct, line)...); err == nil {
			t.Errorf("%q: %s", line, out)
		}
	}
	if out, err := o.ssh(direct...); err == nil || !strings.Contains(out, "no shell") {
		t.Errorf("a shell: %v\n%s", err, out)
	}
	if after := len(w.supervisor.Calls()); after != before {
		t.Errorf("changed something: %q", w.supervisor.Calls()[before:])
	}

	// What the Supervisor refuses comes in words that help
	w.supervisor.Set("state", "startup")
	out, err = run("restart-core")
	if err == nil {
		t.Error("restarted while the Supervisor starts")
	}
	contains(t, out, "still starting", "hold-core is the way out")
	w.supervisor.Set("state", "running")
	w.supervisor.Set("job", "home_assistant_core_start")
	out, _ = run("restart-core")
	contains(t, out, "busy with an earlier start")

	entries := w.status(w.device).Log
	if entries[0].What != "restart-core" || entries[0].By != "kristof" || entries[0].Failed == "" {
		t.Errorf("the log of the client: %+v", entries[0])
	}
}

func TestFallbackAddress(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	target, _ := url.Parse(w.service)
	first := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
	defer first.Close()
	o := &operator{w, t.TempDir()}
	if out, err := o.tool("setup", first.URL, w.service, w.serviceKey, "--key", w.key, "--agent", "none"); err != nil {
		t.Fatal(err, out)
	}
	first.CloseClientConnections()
	first.Close()
	out, err := o.tool("list")
	if err != nil {
		t.Fatal(err, out)
	}
	contains(t, out, "Trying "+w.service, "CLIENT")
}

// With a new version the program has another name, or is in another place.
func TestMovedProgram(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := &operator{w, t.TempDir()}
	program, _ := os.ReadFile(tool)
	old := filepath.Join(t.TempDir(), "lifeline-1.0.0")
	if err := os.WriteFile(old, program, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := o.command(nil, old, "setup", w.service, w.serviceKey, "--key", w.key, "--agent", "none"); err != nil {
		t.Fatal(err, out)
	}
	os.Remove(old)
	if out, err := o.tool("list"); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestForwards(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	port := w.device.ssh[strings.LastIndex(w.device.ssh, ":")+1:]
	direct := []string{"-o", "ProxyCommand=none", "-o", "HostName=127.0.0.1", "-o", "Port=" + port}
	request := "GET / HTTP/1.0\r\n\r\n"
	forward := func(route []string, to string) string {
		args := append([]string{"-F", filepath.Join(o.config, "ssh_config"), "-W", to}, route...)
		out, _ := o.command(strings.NewReader(request), "ssh", append(args, "jan")...)
		return out
	}
	contains(t, forward(direct, "core:80"), "this is Core")
	contains(t, forward(nil, "core:80"), "this is Core")
	contains(t, forward(direct, "page:80"), "Power Pilot Lifeline", w.device.id)
	for _, to := range []string{w.device.web, "127.0.0.1:22", "supervisor:80", "192.0.2.1:80", "localhost:8099"} {
		if out := forward(direct, to); !strings.Contains(out, "only core and page") {
			t.Errorf("%s: %s", to, out)
		}
	}
	if out, err := o.ssh(append(direct, "-N", "-R", "0:127.0.0.1:80", "jan")...); err == nil || !strings.Contains(out, "remote port forwarding failed") {
		t.Errorf("listens on the device: %v\n%s", err, out)
	}
	web := 0
	for _, e := range w.status(w.device).Log {
		if e.What == "web" {
			web++
		}
	}
	if web != 1 {
		t.Errorf("the web interface is %d times in the log", web)
	}

	// The service itself forwards to devices and nothing else
	for _, to := range []string{"127.0.0.1:22", "core:22", w.device.id + ":80", "AAAA-AAAA-AAAA-AAAA:22"} {
		out, err := o.ssh("-W", to, "lifeline-service")
		if err == nil || !strings.Contains(out, "open failed") {
			t.Errorf("through the service to %s: %v\n%s", to, err, out)
		}
	}
	if out, err := o.ssh("lifeline-service", "sh"); err == nil {
		t.Errorf("the service ran a command: %s", out)
	}
	if out, err := o.ssh("lifeline-service", "forget", w.device.id); err != nil {
		t.Errorf("forget: %v\n%s", err, out)
	}
}

func TestOpen(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	// Instead of the browser of who runs the test
	bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "seen")
	for _, name := range []string{"open", "xdg-open"} {
		w.write(filepath.Join(bin, name), "#!/bin/sh\necho \"$1\" >"+seen+"\n")
		os.Chmod(filepath.Join(bin, name), 0o755)
	}
	for _, test := range []struct{ option, want string }{
		{"--via=" + w.device.ssh, "this is Core"},
		{"--page", w.device.id},
	} {
		os.Remove(seen)
		cmd := exec.Command(tool, "open", "jan", test.option)
		cmd.Env = append(os.Environ(), "LIFELINE_CONFIG="+o.config, "PATH="+bin+":"+os.Getenv("PATH"))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var address []byte
		w.wait("the browser", func() bool { address, _ = os.ReadFile(seen); return len(address) > 0 })
		contains(t, get(strings.TrimSpace(string(address))), test.want)
		syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) // ctrl-C goes to ssh as well
		cmd.Wait()
	}
}

func TestStranger(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	good := w.operator(w.key)
	good.add("jan", w.device)
	key, _ := newOperator(t)
	bad := w.operator(key) // anybody can do this part
	if out, err := bad.tool("list"); err == nil || !strings.Contains(out, "Permission denied") && !strings.Contains(out, "authentication failures") {
		t.Errorf("list: %v\n%s", err, out)
	}
	if out, err := bad.tool("add", "jan", w.device.id, "--via", w.device.ssh); err != nil {
		t.Fatal(err, out) // the public key of a device is public
	}
	if out, err := bad.tool("run", "jan", "status", "--via", w.device.ssh); err == nil {
		t.Errorf("status: %s", out)
	}
	if out, err := bad.tool("setup", w.service, "SHA256:"+strings.Repeat("A", 43), "--key", key); err == nil {
		t.Errorf("accepted a service with another key: %s", out)
	}
	if out, err := bad.tool("setup", w.service, w.serviceKey); err == nil || !strings.Contains(out, "which key") {
		t.Errorf("would offer all keys of the agent: %s", out)
	}
	if len(w.status(w.device).Log) != 0 {
		t.Error("a stranger is in the log")
	}
}

func TestAccessSwitchedOff(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]any{"remote_access": false})
	o := w.operator(w.key)
	o.add("jan", w.device)
	if conn, err := net.Dial("tcp", w.device.ssh); err == nil {
		conn.Close()
		t.Error("the direct way is open")
	}
	out, err := o.tool("run", "jan", "status")
	if err == nil {
		t.Errorf("came in:\n%s", out)
	}
	contains(t, out, "the client switched access off")
	out, _ = o.tool("list")
	contains(t, out, "access is off")
}

// The client does not have to restart the app to keep operators out.
func TestSwitchAccessOff(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	direct := func() error { _, err := o.tool("run", "jan", "status", "--via", w.device.ssh); return err }
	if err := direct(); err != nil {
		t.Fatal(err)
	}
	w.supervisor.Set("access", "off")
	w.wait("the switch on the page", func() bool { return !w.status(w.device).Access })
	if direct() == nil {
		t.Error("came in through the tunnel")
	}
	w.wait("the next call", func() bool { return strings.Contains(w.status(w.device).LastMessage, `"remote_access":false`) })
	out, err := o.tool("run", "jan", "status")
	if err == nil {
		t.Errorf("came in through the service:\n%s", out)
	}
	contains(t, out, "the client switched access off")

	// Only a clear answer of the Supervisor changes it
	w.supervisor.Set("access", "unknown")
	time.Sleep(3 * minute)
	if w.status(w.device).Access {
		t.Error("switched access on by itself")
	}
	w.supervisor.Set("access", "on")
	w.wait("the switch on the page", func() bool { return w.status(w.device).Access })
	w.supervisor.Set("access", "unknown")
	time.Sleep(3 * minute)
	if err := direct(); err != nil {
		t.Errorf("locked out: %v", err)
	}
}

// A service that was taken over sends an operator to another device, or uses a
// ticket or message that it saw before.
func TestServiceThatLies(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	other := w.startDevice(t.TempDir(), nil)
	o.add("piet", other)

	// Joined to the wrong device: the key does not fit the name
	file := filepath.Join(o.config, "ssh_config")
	settings, _ := os.ReadFile(file)
	w.write(file, strings.Replace(string(settings), "HostName "+w.device.id, "HostName "+other.id, 1))
	out, err := o.ssh("jan", "status") // our tool would write the file again
	if err == nil {
		t.Errorf("talked to the wrong device:\n%s", out)
	}
	contains(t, out, "Host key verification failed")
	w.write(file, string(settings))

	// The key of one device with the ID of another
	if out, err := o.tool("add", "els", "ABCD-EFGH-IJKL-2345", "--via", w.device.ssh); err == nil || !strings.Contains(out, "DON'T TRUST") {
		t.Errorf("took another key: %s", out)
	}

	for name, ticket := range map[string]string{"none": "", "made up": "AAAABBBBCCCCDDDDEEEEFFFF22"} {
		request, _ := http.NewRequest("GET", w.service+"/v1/device", nil)
		request.Header.Set("Authorization", "Bearer "+ticket)
		response, err := http.DefaultClient.Do(request)
		if err != nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("ticket %s: %v, %v", name, err, response)
		}
	}
}

func TestReplay(t *testing.T) {
	t.Parallel()
	// A proxy between the device and the service that keeps what it sees
	w := newWorld(t, nil)
	target, _ := url.Parse(w.service)
	var polls [][]byte
	var tickets []string
	pass := httputil.NewSingleHostReverseProxy(target)
	seen := make(chan struct{}, 100)
	spy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/poll" {
			body, _ := io.ReadAll(r.Body)
			polls = append(polls, body)
			r.Body = io.NopCloser(bytes.NewReader(body))
		} else {
			tickets = append(tickets, r.Header.Get("Authorization"))
		}
		pass.ServeHTTP(rw, r)
		seen <- struct{}{}
	}))
	defer spy.Close()
	w.write(filepath.Join(w.trust, "servers"), spy.URL)
	device := w.startDevice(t.TempDir(), nil)
	o := w.operator(w.key)
	o.add("jan", device)
	if out, err := o.tool("run", "jan", "status"); err != nil {
		t.Fatal(err, out)
	}
	device.stop()
	<-seen

	response, err := http.Post(w.service+"/v1/poll", "application/json", bytes.NewReader(polls[0]))
	if err != nil || response.StatusCode != http.StatusConflict {
		t.Errorf("an old message: %v, %v", err, response.Status)
	}
	request, _ := http.NewRequest("GET", w.service+"/v1/device", nil)
	request.Header.Set("Authorization", tickets[0])
	if response, err := http.DefaultClient.Do(request); err != nil || response.StatusCode != http.StatusForbidden {
		t.Errorf("an old ticket: %v, %v", err, response.Status)
	}
	big := fmt.Sprintf(`{"message":"%s"}`, strings.Repeat("a", 5000))
	if response, err := http.Post(w.service+"/v1/poll", "", strings.NewReader(big)); err != nil || response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a long message: %v, %v", err, response.Status)
	}
	for _, path := range []string{"/", "/v1", "/v1/devices", "/v1/poll"} {
		if get(w.service+path) != "" {
			t.Errorf("%s has an answer", path)
		}
	}
}

func TestRepairsByItself(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.wait("the first look", func() bool { return !w.status(w.device).Starting })
	if problems := w.status(w.device).Problems; len(problems) > 0 && problems[0] != "service" {
		t.Errorf("problems on a good device: %q", problems)
	}
	w.supervisor.Set("tunnel", "error")
	w.wait("a restart of the tunnel app", func() bool { return slices.Contains(w.supervisor.Calls(), "/addons/abc_newt/restart") })
	w.supervisor.Set("core", "down")
	w.wait("a restart of Core", func() bool { return slices.Contains(w.supervisor.Calls(), "/core/restart {}") })
	w.wait("all to be well", func() bool { return len(w.status(w.device).Problems) == 0 })
	entries := w.status(w.device).Log
	if len(entries) != 2 || entries[0].Why != "core-down" || entries[1].Why != "tunnel-error" || entries[0].By != "" {
		t.Errorf("log: %+v", entries)
	}
	w.wait("a message about it", func() bool {
		return strings.Contains(w.status(w.device).LastMessage, `"last_repair":{"what":"restart-core"`)
	})

	// The identity and the memory survive a restart, and the first start was only once
	w.device.stop()
	again := w.startDevice(w.device.data, nil)
	if again.id != w.device.id || len(w.status(again).Log) != 2 {
		t.Error("forgot who it was or what it did")
	}
	w.wait("the first look", func() bool { return !w.status(again).Starting })
	first := 0
	for _, call := range w.supervisor.Calls() {
		if strings.HasPrefix(call, "/addons/self/options") {
			first++
		}
	}
	if first != 1 {
		t.Errorf("changed its own settings %d times", first)
	}
	if info, err := os.Stat(filepath.Join(again.data, "identity")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("identity: %v, %v", info, err)
	}
}

func TestSafeMode(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	o := w.operator(w.key)
	o.add("jan", w.device)
	isSafe := func() bool { return slices.Contains(w.status(w.device).Problems, "safe") }
	if out, err := o.command(strings.NewReader("y\n"), tool, "run", "jan", "safe-mode", "--via", w.device.ssh); err != nil || !isSafe() {
		t.Fatalf("%v\n%s", err, out)
	}
	w.wait("a message about it", func() bool { return strings.Contains(w.status(w.device).LastMessage, `"core_safe_mode":true`) })
	time.Sleep(10 * minute)
	if !isSafe() {
		t.Error("forgot that Core is in safe mode")
	}
	// Restarts faster than we look
	w.supervisor.Set("core", "down")
	time.Sleep(minute / 5)
	w.supervisor.Set("core", "up")
	w.wait("the end of safe mode", func() bool { return !isSafe() })
}

// Core only listens on one address in the home.
func TestCoreOnOneAddress(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.supervisor.Set("gateway", "::1")
	o := w.operator(w.key)
	o.add("jan", w.device)
	time.Sleep(40 * minute)
	if calls := w.supervisor.Calls(); len(calls) != 1 || slices.Contains(w.status(w.device).Problems, "core") {
		t.Errorf("did not see that Core works: %q", calls)
	}
	args := []string{"-F", filepath.Join(o.config, "ssh_config"), "-W", "core:80", "-o", "ProxyCommand=none", "-o", "HostName=127.0.0.1", "-p", w.device.ssh[strings.LastIndex(w.device.ssh, ":")+1:], "jan"}
	out, _ := o.command(strings.NewReader("GET / HTTP/1.0\r\n\r\n"), "ssh", args...)
	contains(t, out, "this is Core")
}

// Core runs, and only the Supervisor can reach it.
func TestCoreOutOfSight(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.wait("the first look", func() bool { return !w.status(w.device).Starting })
	if got := w.status(w.device).Repairing["core"]; got != "repairs" {
		t.Errorf("before: %s", got)
	}
	w.supervisor.Set("core", "hidden")
	w.wait("a restart of Core", func() bool { return slices.Contains(w.supervisor.Calls(), "/core/restart {}") })
	time.Sleep(40 * minute)
	if calls := w.supervisor.Calls(); len(calls) != 2 {
		t.Errorf("went on repairing: %q", calls)
	}
	if got := w.status(w.device).Repairing["core"]; got != "repairs_stopped" {
		t.Errorf("after: %s", got)
	}
}

func TestRepairSwitchedOff(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]any{"repair": false})
	w.supervisor.Set("tunnel", "error")
	w.supervisor.Set("core", "down")
	time.Sleep(45 * minute)
	if calls := w.supervisor.Calls(); len(calls) != 1 {
		t.Errorf("repaired: %q", calls)
	}
}

func TestTunnelCheck(t *testing.T) {
	t.Parallel()
	var behind atomic.Value // the address of the device, empty when the tunnel is broken
	behind.Store("")
	tunnel := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if behind.Load() == "" {
			http.Error(rw, "no available server", http.StatusBadGateway)
			return
		}
		io.WriteString(rw, get("http://"+behind.Load().(string)+"/alive"))
	}))
	defer tunnel.Close()
	w := newWorld(t, map[string]any{"tunnel_check_url": tunnel.URL})
	checked := func(want string) func() bool {
		return func() bool { return strings.Contains(w.status(w.device).LastMessage, `"tunnel_check":"`+want+`"`) }
	}
	w.wait("a check that never worked", checked("never worked"))
	time.Sleep(15 * minute)
	if calls := w.supervisor.Calls(); len(calls) != 1 {
		t.Errorf("repaired a tunnel because of a wrong address: %q", calls)
	}
	behind.Store(w.device.web)
	w.wait("a check that works", checked("ok"))
	behind.Store("")
	w.wait("a restart of the tunnel app", func() bool { return slices.Contains(w.supervisor.Calls(), "/addons/abc_newt/restart") })
	if why := w.status(w.device).Log[0].Why; why != "tunnel-check" {
		t.Errorf("because %s", why)
	}
}

func TestPage(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.wait("the first call", func() bool { s := w.status(w.device); return s.LastMessage != "" && !s.Failed })
	for language, want := range map[string]string{"en": "Everything works", "nl-BE": "Alles werkt", "fr": "Tout fonctionne", "de": "Alles funktioniert"} {
		request, _ := http.NewRequest("GET", "http://"+w.device.web+"/", nil)
		request.Header.Set("Accept-Language", language)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		page := string(body)
		contains(t, page, want, w.device.id, "kristof", "&#34;counter&#34;", "</html>")
		if strings.Contains(page, "<no value>") || strings.Contains(page, "<script") || strings.Contains(page, "familie-peeters") {
			t.Errorf("%s: something on the page that should not be there", language)
		}
		if policy := response.Header.Get("Content-Security-Policy"); !strings.HasPrefix(policy, "default-src 'none'") {
			t.Errorf("policy %q", policy)
		}
	}
	if alive := get("http://" + w.device.web + "/alive"); alive != w.device.id+"\n" {
		t.Errorf("alive says %q", alive)
	}
	response, err := http.Post("http://"+w.device.web+"/", "", nil)
	if err != nil || response.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("takes a form: %v", response.Status)
	}
}
