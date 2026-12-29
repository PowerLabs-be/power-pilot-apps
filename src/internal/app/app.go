// Package app is Power Pilot Lifeline on a device: it repairs the tunnel and
// Core, calls our service, and lets operators in over SSH.
package app

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/access"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/disk"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

// Config is what differs between a device and a test.
type Config struct {
	Data    string // folder
	Trust   string // folder
	Version string
	SSH     string // address to listen on, like the next one
	Web     string

	Supervisor *supervisor.Client
	Roots      *x509.CertPool // nil: those of the image
	Minute     time.Duration  // everything that waits counts in this. Tests have short ones
}

// options are the switches of the client. What is off here can't be switched on
// from outside.
type options struct {
	Repair         bool   `json:"repair"`
	PhoneHome      bool   `json:"phone_home"`
	RemoteAccess   bool   `json:"remote_access"`
	TunnelApp      string `json:"tunnel_app"`
	TunnelCheckURL string `json:"tunnel_check_url"`
}

// state is what we remember on disk, next to the identity and the log.
type state struct {
	Configured  bool   `json:"configured"` // the first start is done
	CheckWorked string `json:"check_worked,omitempty"`
	Repairs     memory `json:"repairs"`
	SafeMode    bool   `json:"safe_mode,omitempty"` // we started Core in it, and it did not restart since then
}

type app struct {
	Config
	options   options
	identity  ed25519.PrivateKey
	id        string
	operators []trust.Operator
	servers   []string
	journal   *journal
	internet  *internet
	direct    *access.Server
	relayed   *access.Server
	relays    chan struct{} // a slot for each login through the service

	mu     sync.Mutex // for the ones below
	view   view
	call   call
	state  state
	onDisk []byte // the state as it was last written
	// When an operator was last put in the log for the web interface
	webNoted map[string]time.Time

	// Only for the watch loop
	repairs   repairs
	nextCheck time.Time
	problem   string

	coreHidden atomic.Bool // see observation

	watchBeat, phoneBeat atomic.Pointer[time.Time]
}

// Run works until the context ends.
func Run(ctx context.Context, config Config) error {
	a, err := prepare(config)
	if err != nil {
		return err
	}
	log.Printf("Power Pilot Lifeline %s, device ID %s", a.Version, a.id)

	web, err := net.Listen("tcp", a.Web)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: a.pages(), ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	go server.Serve(web)
	defer server.Close()

	if a.options.RemoteAccess {
		direct, err := net.Listen("tcp", a.SSH)
		if err != nil {
			return err
		}
		defer direct.Close()
		go a.direct.Listen(direct, maxLogins, a)
	}

	var loops sync.WaitGroup
	loops.Go(func() { a.watch(ctx) })
	if a.options.PhoneHome {
		loops.Go(func() { a.phoneHome(ctx) })
	}
	loops.Wait()
	log.Print("stopped")
	return nil
}

// maxLogins at the same time, for each of the two ways in. Any app on the device
// can fill the direct one, and that may not block the way through the service.
const maxLogins = 8

func prepare(config Config) (*app, error) {
	a := &app{Config: config, internet: &internet{roots: config.Roots}, relays: make(chan struct{}, maxLogins), webNoted: map[string]time.Time{}}
	a.journal = openJournal(filepath.Join(a.Data, "log.jsonl"))
	var err error
	if a.operators, err = trust.Operators(a.Trust); err != nil {
		return nil, err
	}
	if a.servers, err = trust.Servers(a.Trust); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(a.Data, "options.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &a.options); err != nil {
		return nil, fmt.Errorf("options: %w", err)
	}
	var lost bool
	if a.identity, lost, err = disk.Key(filepath.Join(a.Data, "identity")); err != nil {
		// Reachable under a new ID until the next start beats not reachable
		log.Printf("can't keep the identity: %v", err)
	}
	if lost {
		a.journal.add(entry{Time: time.Now(), What: "new-id", Why: "id-damaged"})
	}
	hostKey, err := ssh.NewSignerFromKey(a.identity)
	if err != nil {
		return nil, err
	}
	a.id = trust.DeviceID(hostKey.PublicKey())
	a.direct, a.relayed = access.New(hostKey, a.operators), access.New(hostKey, a.operators)
	for _, server := range []*access.Server{a.direct, a.relayed} {
		server.Open, server.Idle, server.Total = a.accessOn, 15*a.Minute, 60*a.Minute
	}
	a.direct.Login = 20 * time.Second
	// The operator waited for minutes and then needs his PIN. The service only lets
	// operators get this far, so nobody else can keep us busy with it
	a.relayed.Login = 2 * time.Minute
	a.loadState()
	return a, nil
}

// accessOn is also false when the client switched access off after our start. After
// a start with access off there is no port to log in on, so on needs a restart.
func (a *app) accessOn() bool { return a.options.RemoteAccess && !a.look().accessOff }

func (a *app) stateFile() string { return filepath.Join(a.Data, "state.json") }

func (a *app) loadState() {
	data, err := os.ReadFile(a.stateFile())
	if err == nil {
		err = json.Unmarshal(data, &a.state)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("state: %v, starting with an empty one", err)
		a.state = state{}
	}
	a.onDisk = data
	a.repairs = repairs{memory: a.state.Repairs, minute: a.Minute}
}

// saveState writes only when something changed: the disk can be an SD card.
func (a *app) saveState(change func(*state)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(&a.state)
	data, err := json.Marshal(a.state)
	if err != nil || string(data) == string(a.onDisk) {
		return
	}
	if err := disk.Write(a.stateFile(), data); err != nil {
		log.Printf("state: %v", err)
		return
	}
	a.onDisk = data
}

// alive tells whether the loops still go round. All they do has a time limit
// well below this.
func (a *app) alive(now time.Time) bool {
	recent := func(beat *atomic.Pointer[time.Time]) bool {
		last := beat.Load()
		return last != nil && now.Sub(*last) < 10*time.Minute
	}
	return recent(&a.watchBeat) && (!a.options.PhoneHome || recent(&a.phoneBeat))
}

func beat(b *atomic.Pointer[time.Time]) {
	now := time.Now()
	b.Store(&now)
}

// sleep returns false when the app stops.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
