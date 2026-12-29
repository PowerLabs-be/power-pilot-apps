package message

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
)

func signed(t *testing.T, m Message) []byte {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	body, text, err := Sign(m, key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), strings.ReplaceAll(text[1:20], `"`, `\"`)) {
		t.Fatal("the page would show something else than what is sent")
	}
	return body
}

func TestSignAndOpen(t *testing.T) {
	m := Message{Boot: "B", Counter: 7, App: "1.0.0", DiskFree: "less than 2 GB", Repair: &Repair{"safe-mode", 3}}
	body := signed(t, m)
	if len(body) > 1200 {
		t.Errorf("%d bytes is a lot", len(body))
	}
	got, key, err := Open(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Counter != 7 || got.Repair.HoursAgo != 3 || got.Key != AuthorizedKey(key) {
		t.Errorf("got %+v", got)
	}

	if _, _, err := Open(bytes.Replace(body, []byte("1.0.0"), []byte("9.0.0"), 1)); err == nil {
		t.Error("accepted a changed message")
	}
	// The signature of somebody else
	var one, two envelope
	json.Unmarshal(body, &one)
	json.Unmarshal(signed(t, m), &two)
	one.Signature = two.Signature
	mixed, _ := json.Marshal(one)
	if _, _, err := Open(mixed); err == nil {
		t.Error("accepted the signature of another key")
	}
}

func TestOpenRefuses(t *testing.T) {
	for name, m := range map[string]Message{
		"no boot":    {Counter: 1},
		"no counter": {Boot: "B"},
	} {
		if _, _, err := Open(signed(t, m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m, _, err := Open(signed(t, Message{Boot: "B", Counter: 1, Core: "\x1b[2J", OS: strings.Repeat("a", 50)}))
	if err != nil || m.Core != "??2J" || len(m.OS) != 40 {
		t.Errorf("got %q and %q, %v", m.Core, m.OS, err)
	}
	for _, body := range []string{"", "{}", "null", `{"message":"{}"}`, `{"message":"{\"key\":\"ssh-rsa AAAA\"}"}`} {
		if _, _, err := Open([]byte(body)); err == nil {
			t.Errorf("%s: accepted", body)
		}
	}
}
