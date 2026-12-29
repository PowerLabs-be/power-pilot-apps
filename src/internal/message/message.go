// Package message is what a device tells the service, and the answer.
package message

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"golang.org/x/crypto/ssh"
)

// MaxSize is more than any message or answer needs.
const MaxSize = 4096

const format = 1

// The same key also proves who the device is in SSH. This text in front of what
// it signs here keeps the two apart.
const purpose = "power-pilot-lifeline poll\n"

// Message has no names, addresses, places, serial numbers or text of a log. The
// Lifeline page shows it to the client as it is. Keep it that way.
type Message struct {
	Format  int    `json:"format"`
	Key     string `json:"key"`
	Boot    string `json:"boot"`    // random, new at each start
	Counter uint64 `json:"counter"` // goes up with each message of one start

	App        string `json:"app"`
	Core       string `json:"core"`
	Supervisor string `json:"supervisor"`
	OS         string `json:"os"`
	Machine    string `json:"machine"`

	SupervisorState string  `json:"supervisor_state"`
	CoreReachable   bool    `json:"core_reachable"`
	CoreSafeMode    bool    `json:"core_safe_mode"`
	Tunnel          string  `json:"tunnel"`
	TunnelCheck     string  `json:"tunnel_check"`
	DiskFree        string  `json:"disk_free"`
	Repair          *Repair `json:"last_repair,omitempty"`
	DateSkipped     bool    `json:"certificate_date_skipped"`
	RemoteAccess    bool    `json:"remote_access"`
}

type Repair struct {
	What     string `json:"what"`
	HoursAgo int    `json:"hours_ago"`
}

// TunnelDown is only true when there is a tunnel app.
func (m Message) TunnelDown() bool {
	return m.TunnelCheck == "failed" || slices.Contains([]string{"error", "stopped", "stopping", "unknown"}, m.Tunnel)
}

func (m Message) SupervisorDown() bool { return m.SupervisorState == "unknown" }

// Trouble makes a device call more often.
func (m Message) Trouble() bool { return !m.CoreReachable || m.SupervisorDown() || m.TunnelDown() }

// Answer of the service. A device takes from it when to call again and whether
// an operator waits, nothing else.
type Answer struct {
	Next    int      `json:"next,omitempty"`    // seconds
	Connect []string `json:"connect,omitempty"` // a ticket for each operator that waits
}

type envelope struct {
	Message   string `json:"message"`
	Signature []byte `json:"signature"`
}

// Sign returns the message as it is sent, and its text for the page.
func Sign(m Message, key ed25519.PrivateKey) (body []byte, text string, err error) {
	public, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		return nil, "", err
	}
	m.Format = format
	m.Key = AuthorizedKey(public)
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, "", err
	}
	body, err = json.Marshal(envelope{string(raw), ed25519.Sign(key, append([]byte(purpose), raw...))})
	return body, string(raw), err
}

var odd = regexp.MustCompile(`[^A-Za-z0-9 ._+-]`)

// tame makes a text safe for the screen of an operator. Refusing the message
// would hide a device because of an unusual version number.
func tame(texts ...*string) {
	for _, text := range texts {
		*text = odd.ReplaceAllString((*text)[:min(len(*text), 40)], "?")
	}
}

// Open checks the signature and the contents.
func Open(body []byte) (Message, ssh.PublicKey, error) {
	var e envelope
	var m Message
	if err := json.Unmarshal(body, &e); err != nil {
		return m, nil, err
	}
	if err := json.Unmarshal([]byte(e.Message), &m); err != nil {
		return m, nil, err
	}
	key, err := ParseKey(m.Key)
	if err != nil {
		return m, nil, err
	}
	signature := &ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: e.Signature}
	if err := key.Verify([]byte(purpose+e.Message), signature); err != nil {
		return m, nil, err
	}
	if m.Format != format {
		return m, nil, fmt.Errorf("unknown format %d", m.Format)
	}
	if m.Boot == "" || m.Counter == 0 {
		return m, nil, errors.New("no boot ID or counter")
	}
	tame(&m.Boot, &m.App, &m.Core, &m.Supervisor, &m.OS, &m.Machine, &m.SupervisorState, &m.Tunnel, &m.TunnelCheck, &m.DiskFree)
	if m.Repair != nil {
		tame(&m.Repair.What)
	}
	return m, key, nil
}

// AuthorizedKey writes a public key as "ssh-ed25519 AAAA...".
func AuthorizedKey(key ssh.PublicKey) string {
	line := ssh.MarshalAuthorizedKey(key)
	return string(line[:len(line)-1])
}

// ParseKey reads the public key of a device.
func ParseKey(text string) (ssh.PublicKey, error) {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(text))
	if err != nil {
		return nil, err
	}
	if key.Type() != ssh.KeyAlgoED25519 || len(rest) > 0 || AuthorizedKey(key) != text {
		return nil, errors.New("not the key of a device")
	}
	return key, nil
}

// Device is what the service knows about one device, as in its answer to list.
type Device struct {
	ID        string  `json:"id"`
	Key       string  `json:"key"`
	FirstSeen int64   `json:"first_seen"` // Unix time, like the ones below
	LastSeen  int64   `json:"last_seen"`
	NextCall  int64   `json:"next_call"`
	Doubled   bool    `json:"doubled"` // two boxes use this ID
	Message   Message `json:"message"`
}

// Waiting is what the service tells an operator who waits for a device. It goes
// next to the SSH connection and is only for the screen.
type Waiting struct {
	NextCall  int  `json:"next_call,omitempty"` // seconds from now, negative when it is late
	Connected bool `json:"connected,omitempty"`
}
