package relay

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/disk"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

const (
	maxDevices  = 2000
	forgetAfter = 180 * 24 * time.Hour
	doubledFor  = 7 * 24 * time.Hour
	bootsKept   = 5
)

// device is what we keep of one device: no names, no addresses.
type device struct {
	Key       string          `json:"key"`
	FirstSeen time.Time       `json:"first_seen"`
	LastSeen  time.Time       `json:"last_seen"`
	NextCall  time.Time       `json:"next_call"`
	Boots     []boot          `json:"boots"` // the newest first
	DoubledAt time.Time       `json:"doubled_at,omitzero"`
	Message   message.Message `json:"message"`
}

type boot struct {
	ID      string `json:"id"`
	Counter uint64 `json:"counter"`
}

var (
	errReplay = errors.New("this message was here before")
	errFull   = errors.New("too many new devices")
)

// devices is the list, with a file to keep it in.
type devices struct {
	file string

	mu      sync.Mutex
	all     map[string]*device
	changed bool
}

// openDevices starts with an empty list when it can't read the file. The devices
// are back in the list as soon as they call.
func openDevices(file string) *devices {
	d := &devices{file: file}
	data, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(data, &d.all)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("%s: %v", file, err)
	}
	if err != nil || d.all == nil {
		d.all = map[string]*device{}
	}
	return d
}

func (d *devices) save() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.changed {
		return nil
	}
	data, err := json.Marshal(d.all)
	if err == nil {
		err = disk.Write(d.file, data)
	}
	d.changed = err != nil
	return err
}

// heard notes a message. mayAdd is only called for a device we don't know yet.
func (d *devices) heard(m message.Message, key ssh.PublicKey, now time.Time, mayAdd func() bool) (id string, err error) {
	id = trust.DeviceID(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	known := d.all[id]
	if known == nil {
		if !mayAdd() {
			return "", errFull
		}
		if len(d.all) >= maxDevices {
			d.forgetOldest()
		}
		known = &device{Key: m.Key, FirstSeen: now}
	}
	if known.Key != m.Key {
		return "", errors.New("another key with the same ID")
	}
	at := slices.IndexFunc(known.Boots, func(b boot) bool { return b.ID == m.Boot })
	switch {
	case at < 0:
		known.Boots = append([]boot{{m.Boot, m.Counter}}, known.Boots[:min(len(known.Boots), bootsKept-1)]...)
	case m.Counter <= known.Boots[at].Counter:
		return "", errReplay
	default:
		known.Boots[at].Counter = m.Counter
		if at > 0 {
			// A device never goes back to an earlier start, so there are two
			known.DoubledAt = now
			known.Boots[0], known.Boots[at] = known.Boots[at], known.Boots[0]
		}
	}
	known.LastSeen, known.Message = now, m
	d.all[id] = known
	d.changed = true
	return id, nil
}

func (d *devices) expect(id string, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if known := d.all[id]; known != nil {
		known.NextCall = at
	}
}

func (d *devices) get(id string) (device, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	known := d.all[id]
	if known == nil {
		return device{}, false
	}
	return *known, true
}

func (d *devices) forget(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.all[id] == nil {
		return false
	}
	delete(d.all, id)
	d.changed = true
	return true
}

// forgetOldest makes room by dropping the device that is silent for the longest
// time. So a flood of made up devices pushes itself out, and not the real ones.
func (d *devices) forgetOldest() {
	oldest := ""
	for id, known := range d.all {
		if oldest == "" || known.LastSeen.Before(d.all[oldest].LastSeen) {
			oldest = id
		}
	}
	delete(d.all, oldest)
}

func (d *devices) forgetSilent(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, known := range d.all {
		if now.Sub(known.LastSeen) > forgetAfter {
			delete(d.all, id)
			d.changed = true
		}
	}
}

func (d *devices) list(now time.Time) []message.Device {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := make([]message.Device, 0, len(d.all))
	for id, known := range d.all {
		list = append(list, message.Device{
			ID: id, Key: known.Key,
			FirstSeen: known.FirstSeen.Unix(), LastSeen: known.LastSeen.Unix(), NextCall: known.NextCall.Unix(),
			Doubled: !known.DoubledAt.IsZero() && now.Sub(known.DoubledAt) < doubledFor,
			Message: known.Message,
		})
	}
	slices.SortFunc(list, func(a, b message.Device) int { return strings.Compare(a.ID, b.ID) })
	return list
}
