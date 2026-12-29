package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/message"
)

// In minutes
const (
	callNormal  = 10
	callTrouble = 2
	callSlowest = 60 // the service can't ask for less often, or for more than every minute
	retryMax    = 30
)

// call is the last message to the service.
type call struct {
	text   string
	at     time.Time
	err    error
	worked time.Time // when one last arrived
}

func (a *app) lastCall() call {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.call
}

// calledLately looks back less far than the previous check of the tunnel. When the
// internet goes down, a call from before that may not count for more than one check.
func (a *app) calledLately() bool { return time.Since(a.lastCall().worked) < 4*a.Minute }

// phoneHome tells the service how the device is doing and asks if an operator
// waits. It never gives up.
func (a *app) phoneHome(ctx context.Context) {
	boot := rand.Text()
	counter, failures := uint64(0), 0
	due := time.Now().Add(a.Minute/12 + time.Duration(mathrand.Float64()*55/60*float64(a.Minute)))
	inTrouble := false
	for {
		beat(&a.phoneBeat)
		if !sleep(ctx, min(max(time.Until(due), a.Minute/60), a.Minute)) {
			return
		}
		if a.look().at.IsZero() {
			continue // nothing to tell yet
		}
		trouble := a.message(boot, counter).Trouble()
		if trouble && !inTrouble && failures == 0 {
			due = earliest(due, time.Now().Add(spread(callTrouble*a.Minute)))
		}
		inTrouble = trouble
		if time.Now().Before(due) {
			continue
		}
		answer, server, err := a.callAny(ctx, boot, &counter)
		if err != nil {
			failures++
		} else {
			failures = 0
		}
		due = time.Now().Add(a.pause(answer.Next, failures, trouble))
		for _, ticket := range answer.Connect {
			a.relay(ctx, server, ticket)
		}
	}
}

// pause is the time until the next call. The service may choose it, within
// limits.
func (a *app) pause(asked, failures int, trouble bool) time.Duration {
	switch {
	case failures > 0:
		return spread(min(a.Minute<<min(failures-1, 10), retryMax*a.Minute))
	case asked > 0:
		return time.Duration(min(max(asked, 60), 60*callSlowest)) * a.Minute / 60
	case trouble:
		return spread(callTrouble * a.Minute)
	}
	return spread(callNormal * a.Minute)
}

// spread adds or takes at most a fifth, so not all devices call together.
func spread(d time.Duration) time.Duration {
	return time.Duration((0.8 + 0.4*mathrand.Float64()) * float64(d))
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// callAny tries all addresses, the main one first.
func (a *app) callAny(ctx context.Context, boot string, counter *uint64) (answer message.Answer, server string, err error) {
	for _, server = range a.servers {
		*counter++
		m := a.message(boot, *counter)
		var text string
		answer, text, err = a.callOne(ctx, server, m)
		a.mu.Lock()
		if err == nil {
			if a.call.err != nil || a.call.at.IsZero() {
				log.Printf("called %s", server)
			}
			a.call.worked = time.Now()
		} else if a.call.err == nil {
			log.Printf("calling %s: %v", server, err)
		}
		a.call.text, a.call.at, a.call.err = text, time.Now(), err
		a.mu.Unlock()
		if err == nil {
			break
		}
	}
	return answer, server, err
}

func (a *app) callOne(ctx context.Context, server string, m message.Message) (answer message.Answer, text string, err error) {
	body, text, err := message.Sign(m, a.identity)
	if err != nil {
		return answer, text, err
	}
	client, err := a.internet.client(server)
	if err != nil {
		return answer, text, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/v1/poll", bytes.NewReader(body))
	if err != nil {
		return answer, text, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return answer, text, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, message.MaxSize))
	if err != nil {
		return answer, text, err
	}
	if response.StatusCode != http.StatusOK {
		return answer, text, fmt.Errorf("the service answers %s", response.Status)
	}
	err = json.Unmarshal(data, &answer)
	return answer, text, err
}

func (a *app) message(boot string, counter uint64) message.Message {
	v := a.look()
	m := message.Message{
		Boot: boot, Counter: counter,
		App: a.Version, Core: v.core.Version, Supervisor: v.info.Supervisor, OS: v.info.OS, Machine: v.info.Machine,
		SupervisorState: v.info.State, CoreReachable: v.coreUp, CoreSafeMode: a.inSafeMode(),
		Tunnel: v.tunnel.State, TunnelCheck: v.check, DiskFree: diskStep(v.diskFree),
		DateSkipped: a.internet.dateSkipped.Load(), RemoteAccess: a.options.RemoteAccess,
	}
	if v.noTunnel != "" {
		m.Tunnel = v.noTunnel
	}
	if v.info.State == "" {
		m.SupervisorState = "unknown"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if r := a.state.Repairs; r.Last != "" {
		m.Repair = &message.Repair{What: r.Last, HoursAgo: max(0, int(time.Since(r.LastAt).Hours()))}
	}
	return m
}

// diskStep is as much as we need to know.
func diskStep(gb float64) string {
	switch {
	case gb <= 0:
		return "unknown"
	case gb < 2: // the Supervisor refuses updates then
		return "less than 2 GB"
	case gb < 10:
		return "2-10 GB"
	}
	return "more than 10 GB"
}

// relay opens the way for an operator who waits at the service. The service only
// passes bytes on: the SSH inside is between the operator and this device.
func (a *app) relay(ctx context.Context, server, ticket string) {
	if !a.options.RemoteAccess {
		return
	}
	select {
	case a.relays <- struct{}{}:
	default:
		log.Print("too many operators log in at the same time")
		return
	}
	go func() {
		free := sync.OnceFunc(func() { <-a.relays })
		defer free()
		client, err := a.internet.client(server)
		if err != nil {
			return
		}
		ws, _, err := websocket.Dial(ctx, server+"/v1/device", &websocket.DialOptions{
			HTTPClient: client,
			HTTPHeader: http.Header{"Authorization": {"Bearer " + ticket}},
		})
		if err != nil {
			log.Printf("connecting to an operator: %v", err)
			return
		}
		a.relayed.Serve(ctx, websocket.NetConn(ctx, ws, websocket.MessageBinary), a, free)
	}()
}
