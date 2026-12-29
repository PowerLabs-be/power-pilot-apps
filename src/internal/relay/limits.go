package relay

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// limiter counts per address and in total, in a fixed window. Addresses are only
// in memory, and only until the window ends.
type limiter struct {
	perAddress int
	total      int // zero is no limit
	window     time.Duration

	mu     sync.Mutex
	ends   time.Time
	counts map[netip.Prefix]int
	all    int
}

func (l *limiter) allow(from netip.Prefix, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.ends) {
		l.ends, l.counts, l.all = now.Add(l.window), map[netip.Prefix]int{}, 0
	}
	if l.total > 0 && l.all >= l.total || l.counts[from] >= l.perAddress {
		return false
	}
	l.counts[from]++
	l.all++
	return true
}

// slots limits how many connections are open at the same time.
type slots struct {
	perAddress, total int

	mu   sync.Mutex
	open map[netip.Prefix]int
	all  int
}

func (s *slots) take(from netip.Prefix) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all >= s.total || s.open[from] >= s.perAddress {
		return false
	}
	if s.open == nil {
		s.open = map[netip.Prefix]int{}
	}
	s.open[from]++
	s.all++
	return true
}

func (s *slots) free(from netip.Prefix) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all--
	if s.open[from]--; s.open[from] == 0 {
		delete(s.open, from)
	}
}

// clientAddress finds who called. Every proxy adds the address it sees at the
// end of X-Forwarded-For, and a client can put anything in front of that. So only
// as many from the end count as there are proxies of our own.
func clientAddress(r *http.Request, proxies int) netip.Prefix {
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	address := peer.Addr()
	if proxies > 0 {
		seen := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if len(seen) >= proxies {
			if a, err := netip.ParseAddr(strings.TrimSpace(seen[len(seen)-proxies])); err == nil {
				address = a
			}
		}
	}
	address = address.Unmap().WithZone("")
	bits := 32
	if address.Is6() {
		bits = 48 // the most that one customer gets, a home often has less
	}
	prefix, _ := address.Prefix(bits)
	return prefix
}
