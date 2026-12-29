package main

import (
	"crypto/ed25519"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

func newKey() ssh.PublicKey {
	public, _, _ := ed25519.GenerateKey(nil)
	key, _ := ssh.NewPublicKey(public)
	return key
}

func testConfig(t *testing.T) *config {
	t.Setenv("LIFELINE_CONFIG", t.TempDir())
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	c.URLs, c.Key = []string{"https://lifeline.example"}, "/home/me/key.pub"
	c.known[serviceName] = newKey()
	return c
}

func TestAdd(t *testing.T) {
	c, key := testConfig(t), newKey()
	id := trust.DeviceID(key)
	for _, name := range []string{"", "-oProxyCommand=x", "a b", "a\nHost *", "Jan", serviceName, "*", strings.Repeat("a", 41)} {
		if c.add(name, id, key) == nil {
			t.Errorf("%q is accepted as a name", name)
		}
	}
	if err := c.add("jan", id, newKey()); err == nil || !strings.Contains(err.Error(), "DON'T TRUST") {
		t.Errorf("the key of another device: %v", err)
	}
	if err := c.add("jan", id, key); err != nil {
		t.Fatal(err)
	}
	other := newKey()
	if c.add("jan", trust.DeviceID(other), other) == nil {
		t.Error("replaced the device of a client")
	}
	if c.add("piet", id, key) == nil {
		t.Error("one device with two names")
	}

	again, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := again.clients(); len(got) != 1 || got[0] != "jan" {
		t.Errorf("got %q", got)
	}
	if err := again.remove("jan"); err != nil {
		t.Error(err)
	}
	if again.remove("jan") == nil || again.remove(serviceName) == nil {
		t.Error("removed something that is not there")
	}
}

func TestSSHArguments(t *testing.T) {
	c := testConfig(t)
	key := newKey()
	if err := c.add("jan", trust.DeviceID(key), key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ssh("piet", ""); err == nil {
		t.Error("accepted an unknown client")
	}
	for _, via := range []string{"host", ":22", "-oProxyCommand=x:22"} {
		if _, err := c.ssh("jan", via); err == nil {
			t.Errorf("--via %q: accepted", via)
		}
	}
	cmd, err := c.ssh("jan", "tunnel.example:8022")
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(cmd.Args, " "); !strings.HasSuffix(args, "-o ProxyCommand=none -o HostName=tunnel.example -o Port=8022") {
		t.Error(args)
	}
	c.Key = "/tmp/\"\n  ProxyCommand x"
	if _, err := c.sshConfig(); err == nil {
		t.Error("a path can add settings")
	}
}

func TestScreen(t *testing.T) {
	var out strings.Builder
	fmt.Fprint(screen{&out}, "no\x1b]0;title\x07 entry\r\nfor \u009b2Jyou\x9b\n")
	if got := out.String(); got != "no]0;title entry\nfor 2Jyou\ufffd\n" {
		t.Errorf("got %q", got)
	}
}

func TestParse(t *testing.T) {
	for line, want := range map[string]string{
		"jan status --via a:1": "jan status|a:1",
		"--via a:1 jan status": "jan status|a:1",
		"jan reboot --yes":     "jan reboot --yes|",
	} {
		flags := flag.NewFlagSet("", flag.ContinueOnError)
		via := flags.String("via", "", "")
		words, err := parse(flags, strings.Fields(line))
		if got := strings.Join(words, " ") + "|" + *via; err != nil || got != want {
			t.Errorf("%q gives %q, %v", line, got, err)
		}
	}
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if _, err := parse(flags, []string{"jan", "--what"}); err == nil {
		t.Error("accepted an unknown option")
	}
}

func TestTable(t *testing.T) {
	c := testConfig(t)
	now := time.Now()
	key, stranger, silent, stuck := newKey(), newKey(), newKey(), newKey()
	c.known["jan"], c.known["piet"], c.known["rita"] = key, silent, stuck
	device := func(key ssh.PublicKey, m message.Message) message.Device {
		return message.Device{ID: "XXXX-the-service-lies", Key: message.AuthorizedKey(key), LastSeen: now.Add(-3 * time.Minute).Unix(), NextCall: now.Add(time.Minute).Unix(), Message: m}
	}
	good := message.Message{SupervisorState: "running", CoreReachable: true, RemoteAccess: true, Tunnel: "started", TunnelCheck: "ok", Core: "2026.12.4\x1b[2J"}
	bad, frozen := good, good
	bad.CoreReachable, bad.DateSkipped = false, true
	frozen.SupervisorState, frozen.CoreSafeMode, frozen.RemoteAccess = "unknown", true, false
	out := table(c, []message.Device{device(key, good), device(stranger, bad), device(stuck, frozen)}, now)
	lines := strings.Split(out, "\n")
	for i, want := range [][]string{
		{"CLIENT", "WARNINGS"},
		{"(new)", trust.DeviceID(stranger), "CORE DOWN", "wrong clock"},
		{"jan", trust.DeviceID(key), "ok", "3m ago"},
		{"piet", trust.DeviceID(silent), "never called"},
		{"rita", trust.DeviceID(stuck), "SUPERVISOR DOWN", "Core in safe mode", "access is off"},
	} {
		for _, part := range want {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %d has no %q: %q", i, part, lines[i])
			}
		}
	}
	if strings.ContainsAny(out, "\x1b") || strings.Contains(out, "lies") {
		t.Error("shows what the service made up")
	}
}

func TestTell(t *testing.T) {
	for seconds, want := range map[int]string{540: "within 9 minutes", 30: "within a minute", -30: "within a minute", -4000: "late"} {
		if got := tell(message.Waiting{NextCall: seconds}); !strings.Contains(got, want) {
			t.Errorf("%d: %s", seconds, got)
		}
	}
}
