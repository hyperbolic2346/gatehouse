package api

import (
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Failed logins allowed before further attempts are refused. The per-address
// limit stops ordinary guessing. The per-username limit is much higher: it
// only slows guessing spread over many addresses, so that an outsider cannot
// easily lock a real user out.
const (
	maxFailuresPerAddress  = 10
	addressFailureWindow   = 15 * time.Minute
	maxFailuresPerUsername = 100
	usernameFailureWindow  = time.Hour
)

// attemptWindow counts attempts per key over a fixed window that starts at
// the key's first attempt.
type attemptWindow struct {
	max     int
	window  time.Duration
	entries map[string]*attemptEntry
}

type attemptEntry struct {
	count int
	reset time.Time
}

func (a *attemptWindow) prune(now time.Time) {
	for k, e := range a.entries {
		if !now.Before(e.reset) {
			delete(a.entries, k)
		}
	}
}

// wait returns how long key must wait before another attempt, or zero.
func (a *attemptWindow) wait(key string, now time.Time) time.Duration {
	if e := a.entries[key]; e != nil && e.count >= a.max && now.Before(e.reset) {
		return e.reset.Sub(now)
	}
	return 0
}

func (a *attemptWindow) add(key string, now time.Time) {
	e := a.entries[key]
	if e == nil {
		e = &attemptEntry{reset: now.Add(a.window)}
		a.entries[key] = e
	}
	e.count++
}

func (a *attemptWindow) remove(key string) {
	if e := a.entries[key]; e != nil && e.count > 0 {
		e.count--
	}
}

// loginLimiter refuses logins after too many recent failures. Counts are kept
// in memory, so a restart clears them. The zero value is ready to use.
type loginLimiter struct {
	mu         sync.Mutex
	now        func() time.Time // nil means time.Now
	byAddress  attemptWindow
	byUsername attemptWindow
}

// begin counts an attempt before the password is checked, so that parallel
// requests cannot slip past the limit. When the attempt is refused it returns
// how long to wait. Call succeeded to take back an attempt that logged in.
func (l *loginLimiter) begin(address, username string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	if l.byAddress.entries == nil {
		l.byAddress = attemptWindow{maxFailuresPerAddress, addressFailureWindow, map[string]*attemptEntry{}}
		l.byUsername = attemptWindow{maxFailuresPerUsername, usernameFailureWindow, map[string]*attemptEntry{}}
	}
	l.byAddress.prune(now)
	l.byUsername.prune(now)

	address, username = addressKey(address), usernameKey(username)
	if wait := max(l.byAddress.wait(address, now), l.byUsername.wait(username, now)); wait > 0 {
		return wait
	}
	l.byAddress.add(address, now)
	l.byUsername.add(username, now)
	return 0
}

func (l *loginLimiter) succeeded(address, username string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.byAddress.remove(addressKey(address))
	l.byUsername.remove(usernameKey(username))
}

// usernameKey matches how GetUserByUsername compares names.
func usernameKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// addressKey groups IPv6 addresses by /64, since one connection usually has a
// whole /64 to pick from, and drops the port from a RemoteAddr.
func addressKey(address string) string {
	if ap, err := netip.ParseAddrPort(address); err == nil {
		address = ap.Addr().String()
	}
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return "unknown"
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip.String()
}
