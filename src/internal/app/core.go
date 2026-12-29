package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/PowerLabs-be/power-pilot-apps/src/internal/supervisor"
)

func coreAddress(core supervisor.Core) string {
	if core.Address == "" || core.Port == 0 {
		return "172.30.32.1:8123" // until the Supervisor told us
	}
	return net.JoinHostPort(core.Address, strconv.Itoa(core.Port))
}

// reachCore finds where Core listens, and whether it answers there. The client can
// let it listen on one address in the home only, and then the usual one refuses.
func (a *app) reachCore(ctx context.Context, core supervisor.Core) (address string, up bool) {
	address = coreAddress(core)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		_, port, _ := net.SplitHostPort(address)
		own, _ := a.Supervisor.Addresses(ctx)
		for _, ip := range own {
			other := net.JoinHostPort(ip.String(), port)
			if conn, err = dialer.DialContext(ctx, "tcp", other); err == nil {
				address = other
				break
			}
		}
	}
	if err != nil {
		return "", false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	return address, answers(conn, core.SSL)
}

// answers is true with any byte back, also of an error page or of a server that
// wants a certificate from us: the web server of Core runs then.
func answers(conn net.Conn, ssl bool) bool {
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	heard := &hearing{Conn: conn}
	if ssl {
		// The certificate is for another name. We send and believe nothing here
		tls.Client(heard, &tls.Config{InsecureSkipVerify: true}).Handshake()
	} else {
		fmt.Fprintf(heard, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", conn.RemoteAddr())
		heard.Read(make([]byte, 1))
	}
	return heard.something
}

type hearing struct {
	net.Conn
	something bool
}

func (h *hearing) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	h.something = h.something || n > 0
	return n, err
}

func (a *app) inSafeMode() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.SafeMode
}

func (a *app) setSafeMode(on bool) { a.saveState(func(s *state) { s.SafeMode = on }) }

// stayedUp waits, and returns false when Core stops in that time. Nobody tells us
// whether Core runs in safe mode: it does when we started it that way, until its
// next restart. That can take seconds, so a look every minute would miss it, but
// it does break a connection.
func stayedUp(ctx context.Context, address string, d time.Duration) bool {
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	conn.SetReadDeadline(time.Now().Add(d))
	_, err = conn.Read(make([]byte, 1))
	return errors.Is(err, os.ErrDeadlineExceeded) || ctx.Err() != nil
}
