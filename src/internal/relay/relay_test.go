package relay

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func yes() bool { return true }

func publicKey() ssh.PublicKey {
	public, _, _ := ed25519.GenerateKey(nil)
	key, _ := ssh.NewPublicKey(public)
	return key
}

func TestDevices(t *testing.T) {
	file := filepath.Join(t.TempDir(), "devices.json")
	d := openDevices(file)
	key, now := publicKey(), time.Now()
	hear := func(boot string, counter uint64) (string, error) {
		return d.heard(message.Message{Key: message.AuthorizedKey(key), Boot: boot, Counter: counter}, key, now, yes)
	}
	doubled := func() bool { return d.list(now)[0].Doubled }

	id, err := hear("first", 1)
	if err != nil {
		t.Fatal(err)
	}
	hear("first", 5)
	for _, counter := range []uint64{5, 4, 1} {
		if _, err := hear("first", counter); !errors.Is(err, errReplay) {
			t.Errorf("counter %d again: %v", counter, err)
		}
	}
	if _, err := hear("second", 1); err != nil || doubled() {
		t.Errorf("a restart is normal: %v", err)
	}
	if _, err := hear("first", 5); !errors.Is(err, errReplay) {
		t.Errorf("an old message of an earlier start: %v", err)
	}
	if doubled() {
		t.Error("anybody could mark a device with an old message")
	}
	if _, err := hear("first", 6); err != nil || !doubled() {
		t.Error("did not see that two boxes have this key")
	}

	if err := d.save(); err != nil {
		t.Fatal(err)
	}
	again := openDevices(file)
	if len(again.all) != 1 || again.all[id].Boots[0].Counter != 6 {
		t.Errorf("after a restart: %+v", again.all[id])
	}
	again.forgetSilent(now.Add(forgetAfter - time.Hour))
	if len(again.all) != 1 {
		t.Error("forgot it too early")
	}
	again.forgetSilent(now.Add(forgetAfter + time.Hour))
	if len(again.all) != 0 {
		t.Error("still knows a device that is silent for half a year")
	}

	other := publicKey()
	m := message.Message{Key: message.AuthorizedKey(other), Boot: "a", Counter: 1}
	if _, err := d.heard(m, other, now, func() bool { return false }); !errors.Is(err, errFull) {
		t.Errorf("no limit on new devices: %v", err)
	}
}

// All devices come back by themselves after the list is lost.
func TestLostList(t *testing.T) {
	trust := t.TempDir()
	os.WriteFile(filepath.Join(trust, "operators"), []byte(message.AuthorizedKey(publicKey())+" test\n"), 0o600)
	s, err := open(Config{Data: t.TempDir(), Trust: trust})
	if err != nil {
		t.Fatal(err)
	}
	const clients = 300
	for i := range clients {
		_, key, _ := ed25519.GenerateKey(nil)
		body, _, err := message.Sign(message.Message{Boot: "a", Counter: 1}, key)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/poll", bytes.NewReader(body))
		r.RemoteAddr = fmt.Sprintf("198.51.%d.%d:5", 100+i/250, i%250)
		w := httptest.NewRecorder()
		s.poll(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("device %d: %d %s", i, w.Code, w.Body)
		}
	}
}

func TestFullList(t *testing.T) {
	d := openDevices(filepath.Join(t.TempDir(), "devices.json"))
	start := time.Now()
	now := start
	hear := func(key ssh.PublicKey, counter uint64) string {
		id, err := d.heard(message.Message{Key: message.AuthorizedKey(key), Boot: "a", Counter: counter}, key, now, yes)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	real := publicKey()
	id := hear(real, 1)
	for i := range maxDevices + 10 {
		now = now.Add(time.Second)
		hear(publicKey(), 1)
		if i%100 == 0 {
			hear(real, uint64(i+2))
		}
	}
	if len(d.all) != maxDevices {
		t.Errorf("%d devices", len(d.all))
	}
	if known, _ := d.get(id); !known.FirstSeen.Equal(start) {
		t.Error("made up devices pushed out a real one")
	}
}

func TestLimiter(t *testing.T) {
	a, b := clientAddress(from("192.0.2.1:5"), 0), clientAddress(from("192.0.2.2:5"), 0)
	l := limiter{perAddress: 2, total: 3, window: time.Minute}
	now := time.Now()
	got := []bool{l.allow(a, now), l.allow(a, now), l.allow(a, now), l.allow(b, now), l.allow(b, now), l.allow(a, now.Add(time.Minute))}
	want := []bool{true, true, false, true, false, true}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("number %d: %t", i, got[i])
		}
	}
	s := slots{perAddress: 1, total: 5}
	if !s.take(a) || s.take(a) || !s.take(b) {
		t.Error("slots per address")
	}
	s.free(a)
	if !s.take(a) || s.all != 2 {
		t.Error("a free slot")
	}
}

func from(remote string, forwarded ...string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = remote
	r.Header["X-Forwarded-For"] = forwarded
	return r
}

func TestClientAddress(t *testing.T) {
	for name, test := range map[string]struct {
		request *http.Request
		proxies int
		want    string
	}{
		"no proxy":                 {from("192.0.2.1:5", "198.51.100.9"), 0, "192.0.2.1/32"},
		"one proxy":                {from("10.0.0.1:5", "198.51.100.9"), 1, "198.51.100.9/32"},
		"client makes one up":      {from("10.0.0.1:5", "203.0.113.7, 198.51.100.9"), 1, "198.51.100.9/32"},
		"in two headers":           {from("10.0.0.1:5", "203.0.113.7", "198.51.100.9"), 1, "198.51.100.9/32"},
		"two proxies":              {from("10.0.0.1:5", "203.0.113.7, 198.51.100.9, 10.0.0.2"), 2, "198.51.100.9/32"},
		"proxy without the header": {from("10.0.0.1:5"), 1, "10.0.0.1/32"},
		"nonsense":                 {from("10.0.0.1:5", "hello"), 1, "10.0.0.1/32"},
		"IPv6 is a whole home":     {from("[2001:db8:1:2:3::4]:5"), 0, "2001:db8:1:2::/64"},
		"IPv4 in IPv6":             {from("[::ffff:192.0.2.1]:5"), 0, "192.0.2.1/32"},
	} {
		if got := clientAddress(test.request, test.proxies).String(); got != test.want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestTickets(t *testing.T) {
	s := &service{waiters: map[string][]*waiter{}, tickets: map[string]ticket{}, busy: map[string]time.Time{}}
	now := time.Now()
	w := &waiter{device: "A"}
	s.enter(w)
	if got := s.invite("B", now); len(got) != 0 {
		t.Error("a ticket for another device")
	}
	tickets := s.invite("A", now)
	if len(tickets) != 1 || len(s.invite("A", now)) != 0 {
		t.Fatal("not one ticket")
	}
	if s.redeem("", now) != nil || s.redeem("guess", now) != nil {
		t.Error("took a wrong ticket")
	}
	if s.redeem(tickets[0], now) != w || s.redeem(tickets[0], now) != nil {
		t.Error("a ticket is not for once")
	}
	late := s.invite("A", now.Add(ticketValid))
	if len(late) != 1 || s.redeem(late[0], now.Add(3*ticketValid)) != nil {
		t.Error("took a ticket that ended")
	}
	if !s.leave(w) || s.leave(w) {
		t.Error("only one can have a waiter")
	}
	if !s.isBusy("A", now) || s.isBusy("A", now.Add(2*busyFor)) {
		t.Error("busy for the wrong time")
	}
	for range waitersMax {
		s.enter(&waiter{device: "A"})
	}
	if s.enter(&waiter{device: "A"}) {
		t.Error("too many waiters")
	}
}
