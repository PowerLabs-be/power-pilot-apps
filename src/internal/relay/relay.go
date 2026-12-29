// Package relay is the service that devices call and where operators wait for
// them. It joins the two and passes bytes on. The SSH in those bytes is between
// the operator and the device, so nothing here can read it or give a command.
package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/access"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/disk"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
	"github.com/PowerLabs-be/power-pilot-apps/src/internal/trust"
)

const (
	waitMax     = 30 * time.Minute
	waitersMax  = 3 // for one device
	ticketValid = time.Minute
	callNormal  = 10 * time.Minute // what devices do by themselves, like the next one
	callTrouble = 2 * time.Minute
	// After an operator asked for a device it calls every minute for a while, so
	// his next command does not have to wait long
	callBusy = time.Minute
	busyFor  = 30 * time.Minute
)

type Config struct {
	Data           string // folder
	Trust          string // folder
	Listen         string
	TLSCert        string // file, empty behind a proxy that does TLS
	TLSKey         string
	TrustedProxies int // in front of us that add to X-Forwarded-For
}

type service struct {
	Config
	devices *devices
	access  *access.Server

	polls, newDevices limiter
	logins            slots // of operators, until they are logged in

	mu      sync.Mutex // for the ones below
	waiters map[string][]*waiter
	tickets map[string]ticket
	busy    map[string]time.Time // when an operator last stopped waiting for a device
}

// waiter is an operator who waits for a device.
type waiter struct {
	device string
	conn   chan net.Conn
	// Until when a device can use the last ticket for this operator
	invited time.Time
}

type ticket struct {
	waiter *waiter
	ends   time.Time
}

// Run serves until the context ends.
func Run(ctx context.Context, config Config) error {
	s, err := open(config)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           s.handler(ctx),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    8 << 10,
	}
	failed := make(chan error, 1)
	go func() {
		if s.TLSCert != "" {
			failed <- server.ServeTLS(listener, s.TLSCert, s.TLSKey)
		} else {
			failed <- server.Serve(listener)
		}
	}()
	defer server.Close()
	for {
		select {
		case err := <-failed:
			return errors.Join(err, s.devices.save())
		case <-ctx.Done():
			return s.devices.save()
		case <-time.After(time.Minute):
			s.tidy(time.Now())
			if err := s.devices.save(); err != nil {
				log.Printf("can't save: %v", err)
			}
		}
	}
}

func open(config Config) (*service, error) {
	operators, err := trust.Operators(config.Trust)
	if err != nil {
		return nil, err
	}
	key, _, err := disk.Key(filepath.Join(config.Data, "host_key"))
	if err != nil {
		return nil, err
	}
	hostKey, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}
	s := &service{
		Config:  config,
		devices: openDevices(filepath.Join(config.Data, "devices.json")),
		access:  access.New(hostKey, operators),
		// Strangers can call too, so what they do may not count for a device we know.
		// Behind one address there can be many, and each calls once a minute at most
		polls: limiter{perAddress: 120, window: time.Minute},
		// After the list is lost, all devices have to come back in one round of calls
		newDevices: limiter{perAddress: 10, total: maxDevices, window: time.Hour},
		// Each can take half a MB, and together they have to fit in a small container
		logins:  slots{perAddress: 5, total: 200},
		waiters: map[string][]*waiter{},
		tickets: map[string]ticket{},
		busy:    map[string]time.Time{},
	}
	s.access.Login = time.Minute
	s.access.Total = waitMax + 70*time.Minute // the device ends it after 60
	log.Printf("%d devices, key of the service: %s", len(s.devices.all), ssh.FingerprintSHA256(hostKey.PublicKey()))
	return s, nil
}

func (s *service) handler(ctx context.Context) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /v1/poll", s.poll)
	mux.HandleFunc("GET /v1/device", func(w http.ResponseWriter, r *http.Request) { s.device(ctx, w, r) })
	mux.HandleFunc("GET /v1/operator", func(w http.ResponseWriter, r *http.Request) { s.operator(ctx, w, r) })
	return mux
}

// poll takes the message of a device and tells it who waits.
func (s *service) poll(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	from := clientAddress(r, s.TrustedProxies)
	if !s.polls.allow(from, now) {
		http.Error(w, "too many messages", http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, message.MaxSize))
	if err != nil {
		http.Error(w, "too long", http.StatusRequestEntityTooLarge)
		return
	}
	m, key, err := message.Open(body)
	if err != nil {
		http.Error(w, "not a valid message", http.StatusBadRequest)
		return
	}
	id, err := s.devices.heard(m, key, now, func() bool { return s.newDevices.allow(from, now) })
	switch {
	case errors.Is(err, errFull):
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	answer := message.Answer{Connect: s.invite(id, now)}
	next := callNormal * 6 / 5 // devices take up to a fifth more, or less
	switch {
	case s.isBusy(id, now):
		next = callBusy
		answer.Next = int(callBusy / time.Second)
	case m.Trouble():
		next = callTrouble * 6 / 5
	}
	s.devices.expect(id, now.Add(next))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
}

// invite makes a ticket for every operator who waits for this device.
func (s *service) invite(id string, now time.Time) (tickets []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.waiters[id] {
		if now.Before(w.invited) {
			continue
		}
		w.invited = now.Add(ticketValid)
		text := rand.Text()
		s.tickets[text] = ticket{w, w.invited}
		tickets = append(tickets, text)
	}
	return tickets
}

func (s *service) isBusy(id string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiters[id]) > 0 || now.Sub(s.busy[id]) < busyFor
}

// device joins a device to the operator its ticket is for.
func (s *service) device(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	text, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	guest := s.redeem(text, time.Now())
	if guest == nil {
		http.Error(w, "no valid ticket", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	if !s.leave(guest) {
		conn.Close()
		return
	}
	guest.conn <- conn
}

func (s *service) redeem(text string, now time.Time) *waiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, found := s.tickets[text]
	delete(s.tickets, text)
	if !found || now.After(t.ends) {
		return nil
	}
	return t.waiter
}

// leave takes a waiter from the list. Only the first who does this gets true, so
// a device is never handed to an operator who just gave up.
func (s *service) leave(w *waiter) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := slices.Index(s.waiters[w.device], w)
	if at < 0 {
		return false
	}
	s.waiters[w.device] = slices.Delete(s.waiters[w.device], at, at+1)
	if len(s.waiters[w.device]) == 0 {
		delete(s.waiters, w.device)
	}
	s.busy[w.device] = time.Now()
	return true
}

func (s *service) enter(w *waiter) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiters[w.device]) >= waitersMax {
		return false
	}
	s.waiters[w.device] = append(s.waiters[w.device], w)
	return true
}

func (s *service) tidy(now time.Time) {
	s.devices.forgetSilent(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	for text, t := range s.tickets {
		if now.After(t.ends) {
			delete(s.tickets, text)
		}
	}
	for id, at := range s.busy {
		if now.Sub(at) > busyFor {
			delete(s.busy, id)
		}
	}
}

// operator gives an SSH connection to the service itself.
func (s *service) operator(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	from := clientAddress(r, s.TrustedProxies)
	if !s.logins.take(from) {
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	free := sync.OnceFunc(func() { s.logins.free(from) })
	defer free()
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	s.access.Serve(ctx, websocket.NetConn(ctx, ws, websocket.MessageBinary), &desk{s, ws}, free)
}

// desk serves one operator who logged in.
type desk struct {
	*service
	ws *websocket.Conn
}

func (d *desk) Command(operator, line string, out io.Writer) uint32 {
	what, id, _ := strings.Cut(line, " ")
	switch {
	case line == "list":
		json.NewEncoder(out).Encode(d.devices.list(time.Now()))
		return 0
	case what == "forget":
		id, err := trust.ParseDeviceID(id)
		if err == nil && !d.devices.forget(id) {
			err = errors.New("this device is not known")
		}
		if err != nil {
			fmt.Fprintln(out, err)
			return 1
		}
		log.Printf("%s made us forget %s", operator, id)
		return 0
	}
	fmt.Fprintln(out, "the service only knows list and forget <device id>")
	return 1
}

// Forward waits until the device calls and connects to us.
func (d *desk) Forward(ctx context.Context, operator, host string, port uint32) (io.ReadWriteCloser, error) {
	id, err := trust.ParseDeviceID(host)
	if err != nil || port != 22 {
		return nil, errors.New("only port 22 of a device ID")
	}
	known, found := d.devices.ask(id)
	if !found {
		return nil, errors.New("the service never heard of this device")
	}
	if !known.Message.RemoteAccess {
		return nil, errors.New("the client switched access off. Ask to switch it on in the settings of Lifeline")
	}
	w := &waiter{device: id, conn: make(chan net.Conn, 1)}
	if !d.enter(w) {
		return nil, errors.New("enough operators are waiting for this device already")
	}
	log.Printf("%s waits for %s", operator, id)
	d.tell(ctx, message.Waiting{NextCall: int(time.Until(known.NextCall).Seconds())})

	select {
	case conn := <-w.conn:
		d.tell(ctx, message.Waiting{Connected: true})
		log.Printf("%s is connected to %s", operator, id)
		return conn, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(waitMax):
		err = errors.New("the device did not connect within 30 minutes")
	}
	if !d.leave(w) {
		// It came at the last moment
		(<-w.conn).Close()
	}
	return nil, err
}

func (d *desk) tell(ctx context.Context, news message.Waiting) {
	text, _ := json.Marshal(news)
	d.ws.Write(ctx, websocket.MessageText, text)
}
