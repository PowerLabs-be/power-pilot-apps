package app

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

var quiet = log.New(io.Discard, "", 0)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func TestJournal(t *testing.T) {
	file := filepath.Join(t.TempDir(), "log.jsonl")
	j := openJournal(file)
	for range journalMax + 60 {
		j.add(entry{Time: time.Now(), What: "status", By: "a"})
	}
	j.add(entry{Time: time.Now(), What: "reboot", By: "a"})
	data, _ := os.ReadFile(file)
	if lines := strings.Count(string(data), "\n"); lines > journalMax || lines != len(j.newest()) {
		t.Errorf("%d lines in the file, %d in memory", lines, len(j.newest()))
	}

	// A power cut in the middle of a line
	os.WriteFile(file, append(data, `{"time":"2026-`...), 0o600)
	j = openJournal(file)
	if j.newest()[0].What != "reboot" {
		t.Errorf("the newest is %v", j.newest()[0])
	}
	j.add(entry{Time: time.Now(), What: "log", By: "a"})
	if again := openJournal(file).newest(); again[0].What != "log" || again[1].What != "reboot" {
		t.Errorf("got %v, %v", again[0], again[1])
	}
}

func TestFindTunnel(t *testing.T) {
	newt := supervisor.App{Slug: "abc_newt", Name: "Tunnel"}
	pangolin := supervisor.App{Slug: "def_tunnel", Name: "Pangolin CLI"}
	mqtt := supervisor.App{Slug: "core_mosquitto", Name: "Mosquitto"}
	for name, test := range map[string]struct {
		apps          []supervisor.App
		choice        string
		slug, missing string
	}{
		"one":             {[]supervisor.App{mqtt, newt}, "", "abc_newt", ""},
		"by name":         {[]supervisor.App{mqtt, pangolin}, "", "def_tunnel", ""},
		"none":            {[]supervisor.App{mqtt}, "", "", "none"},
		"two":             {[]supervisor.App{newt, pangolin}, "", "", "several"},
		"two, one chosen": {[]supervisor.App{newt, pangolin}, "def_tunnel", "def_tunnel", ""},
		"chosen is gone":  {[]supervisor.App{newt}, "def_tunnel", "", "none"},
	} {
		if app, missing := findTunnel(test.apps, test.choice); app.Slug != test.slug || missing != test.missing {
			t.Errorf("%s: got %q, %q", name, app.Slug, missing)
		}
	}
}

func TestHideSecrets(t *testing.T) {
	secrets := texts(map[string]any{
		"id": "short", "port": 51820.0, "secret": "abcdefgh12345", "list": []any{map[string]any{"token": "abcdefgh"}},
	})
	got := hider(secrets)("id short, abcdefgh12345 and abcdefgh")
	if got != "id short, *** and ***" {
		t.Errorf("got %q", got)
	}
	for line, want := range map[string]string{
		"newt --id a --secret from-secrets-yaml x": "newt --id a --secret *** x",
		`"token": "from-secrets-yaml",`:            `"token": "***",`,
		"NEWT_SECRET=from-secrets-yaml":            "NEWT_SECRET=***",
		"Authorization: Bearer from-some-app":      "Authorization: Bearer ***",
		"api_key=from-some-app":                    "api_key=***",
		"mqtt://jan:p4ss@10.0.0.5:1883 failed":     "mqtt://jan:***@10.0.0.5:1883 failed",
		"http://10.0.0.5:8123/a@b":                 "http://10.0.0.5:8123/a@b",
		"password is wrong":                        "password is wrong",
		"no token\n2026-12-29 next line":           "no token\n2026-12-29 next line",
	} {
		if got := hider(nil)(line); got != want {
			t.Errorf("%q becomes %q", line, got)
		}
	}
}

func TestPause(t *testing.T) {
	a := &app{Config: Config{Minute: time.Minute}}
	between := func(name string, got, low, high time.Duration) {
		t.Helper()
		if got < low || got > high {
			t.Errorf("%s: %s", name, got)
		}
	}
	for range 200 {
		between("normal", a.pause(0, 0, false), 8*time.Minute, 12*time.Minute)
		between("trouble", a.pause(0, 0, true), 96*time.Second, 144*time.Second)
		between("first failure", a.pause(600, 1, false), 48*time.Second, 72*time.Second)
		between("third failure", a.pause(0, 3, true), 192*time.Second, 288*time.Second)
		between("many failures", a.pause(0, 1000, false), 24*time.Minute, 36*time.Minute)
	}
	between("service asks too much", a.pause(1, 0, false), time.Minute, time.Minute)
	between("service asks", a.pause(90, 0, false), 90*time.Second, 90*time.Second)
	between("service says never", a.pause(1<<31, 0, false), time.Hour, time.Hour)
}

func TestLanguages(t *testing.T) {
	for accept, want := range map[string]string{
		"":                        "en",
		"nl-BE,nl;q=0.9,en;q=0.8": "nl",
		"en;q=0.5, fr-BE":         "fr",
		"es, pt;q=0.9, de;q=0.3":  "de",
		"es":                      "en",
		"nl;q=0":                  "en",
		"nl;q=nonsense":           "en",
	} {
		if got := language(accept); got != want {
			t.Errorf("%q gives %s", accept, got)
		}
	}
	for lang, texts := range languages {
		for key := range languages["en"] {
			if texts[key] == "" {
				t.Errorf("%s has no %s", lang, key)
			}
		}
		if len(texts) != len(languages["en"]) {
			t.Errorf("%s has %d texts, and en %d", lang, len(texts), len(languages["en"]))
		}
	}
}

// Every name that can be on the page needs a text.
func TestPageKnowsAllNames(t *testing.T) {
	names := []string{"what_web", "what_new-id"}
	for _, what := range []string{"status", "diagnose", "log", "restart-tunnel", "restart-core", "safe-mode", "core-version", "hold-core", "release-core", "delete-backups", "reboot"} {
		names = append(names, "what_"+what)
	}
	for _, why := range []string{"tunnel-error", "tunnel-check", "core-down", "core-still-down", "id-damaged"} {
		names = append(names, "why_"+why)
	}
	for _, name := range names {
		if languages["en"][name] == "" {
			t.Errorf("no text for %s", name)
		}
	}
}

// Only a call after the first check that failed proves that the internet works.
func TestCallBeforeAnOutageProvesNothing(t *testing.T) {
	a := &app{Config: Config{Minute: time.Minute}}
	for ago, want := range map[time.Duration]bool{2 * time.Minute: true, 5 * time.Minute: false} {
		a.call.worked = time.Now().Add(-ago)
		if a.calledLately() != want {
			t.Errorf("a call of %s ago", ago)
		}
	}
}

// testConfig is what an app needs to start.
func testConfig(t *testing.T) Config {
	data, trust := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(data, "options.json"), []byte("{}"), 0o600)
	os.WriteFile(filepath.Join(trust, "operators"), []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f test\n"), 0o600)
	os.WriteFile(filepath.Join(trust, "servers"), []byte("https://lifeline.example\n"), 0o600)
	return Config{Data: data, Trust: trust, Minute: time.Minute}
}

func TestDamagedIdentity(t *testing.T) {
	config := testConfig(t)
	start := func() *app {
		a, err := prepare(config)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	first := start()
	if log := start().journal.newest(); len(log) > 0 {
		t.Errorf("on a good device: %v", log)
	}
	os.WriteFile(filepath.Join(config.Data, "identity"), []byte("half a k"), 0o600)
	second := start()
	if log := second.journal.newest(); second.id == first.id || len(log) != 1 || log[0].What != "new-id" {
		t.Errorf("%s became %s, log: %v", first.id, second.id, log)
	}
	if third := start(); third.id != second.id || len(third.journal.newest()) != 1 {
		t.Error("did not keep the new identity")
	}
}

func TestStartsWithoutPlaceForTheIdentity(t *testing.T) {
	config := testConfig(t)
	os.Mkdir(filepath.Join(config.Data, "identity"), 0o700) // can't be read, and can't be replaced
	a, err := prepare(config)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.id) != 19 {
		t.Errorf("ID %q", a.id)
	}
	// Who waited for minutes at the service also needs time for a PIN
	if a.direct.Login > 30*time.Second || a.relayed.Login < 2*time.Minute {
		t.Errorf("time to log in: %s direct, %s through the service", a.direct.Login, a.relayed.Login)
	}
}

func TestAlive(t *testing.T) {
	a := &app{options: options{PhoneHome: true}}
	now := time.Now()
	beat(&a.watchBeat)
	if a.alive(now) {
		t.Error("the call loop never started")
	}
	beat(&a.phoneBeat)
	if !a.alive(now) || a.alive(now.Add(11*time.Minute)) {
		t.Error("alive for the wrong time")
	}
}

func TestClean(t *testing.T) {
	e := entry{What: "log", By: "a", Failed: errors.New("\x1b[2Jbad\u009b").Error()}
	if got := clean(e.String()); strings.ContainsAny(got, "\x1b\u009b") {
		t.Errorf("got %q", got)
	}
}
