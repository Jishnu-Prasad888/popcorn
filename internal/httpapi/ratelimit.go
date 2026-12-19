package httpapi

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Public auth endpoints accept unauthenticated requests and each login
// attempt costs an argon2id derivation (~64 MiB and tens of ms). Without
// throttling that is both a brute-force and a CPU/memory denial-of-service
// vector. The limiter is deliberately tiny and dependency-free: an in-process
// token bucket per client plus a failed-attempt lockout. It never touches
// reads or authenticated traffic, tolerates a short burst, and answers
// over-threshold clients with 429 before the password hash ever runs.
//
// Fine-grained policy can live behind a reverse proxy when present; this is
// the single-instance default and remains compatible with that placement.
const (
	// rateLimitCapacity is the burst of requests a client can issue before
	// the refill rate applies.
	rateLimitCapacity = 10
	// rateLimitRefill is the window after which a denied client regains a
	// token.
	rateLimitRefill = time.Second
	// rateLimitFailureThreshold consecutive failures trigger the lockout.
	rateLimitFailureThreshold = 8
	// rateLimitLockout is how long a locked-out client waits.
	rateLimitLockout = 60 * time.Second
	// rateLimitMaxClients bounds tracked state; stale entries are pruned
	// first once it is reached.
	rateLimitMaxClients = 4096
	// maxConcurrentHashes caps password hashes running at once: each takes
	// about 64 MiB, which a small board cannot afford many times over.
	maxConcurrentHashes = 2
	// maxLoginUsernameBytes is well above the 64 an account name may have;
	// longer input is refused before it is stored or logged.
	maxLoginUsernameBytes = 256
)

type clientBucket struct {
	tokens      float64
	lastSeen    time.Time
	consecutive int
	lockedUntil time.Time
}

// rateLimiter is a per-client token bucket with a failed-attempt lockout.
// The token bucket is keyed by IP alone (guards CPU and memory exhaustion, so
// varying the username buys nothing); the lockout folds in the username so
// guessing one account cannot block other logins from the same IP. Both kinds
// of entry share the buckets map.
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*clientBucket
	now     func() time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		buckets: make(map[string]*clientBucket),
		now:     time.Now,
	}
}

// key names a lockout entry. The username is folded as sign-in folds it, so
// padding or re-casing a name does not start a fresh count.
func (rl *rateLimiter) key(ip, username string) string {
	return ip + "\x00" + strings.ToLower(strings.TrimSpace(username))
}

// bucket returns the entry for k, creating it and evicting others as needed to
// stay within rateLimitMaxClients. The caller holds rl.mu.
func (rl *rateLimiter) bucket(k string, now time.Time) *clientBucket {
	if b, ok := rl.buckets[k]; ok {
		return b
	}
	if len(rl.buckets) >= rateLimitMaxClients {
		for old, b := range rl.buckets {
			if now.Sub(b.lastSeen) > 2*rateLimitLockout {
				delete(rl.buckets, old)
			}
		}
		// Still full of recent entries: drop any one that is not locked out.
		for old, b := range rl.buckets {
			if len(rl.buckets) < rateLimitMaxClients {
				break
			}
			if !now.Before(b.lockedUntil) {
				delete(rl.buckets, old)
			}
		}
		// Everything is locked out: the bound still holds.
		for old := range rl.buckets {
			if len(rl.buckets) < rateLimitMaxClients {
				break
			}
			delete(rl.buckets, old)
		}
	}
	b := &clientBucket{tokens: rateLimitCapacity, lastSeen: now}
	rl.buckets[k] = b
	return b
}

// allow reports whether a request from ip for username may proceed, consuming
// a token when it may and consume is true. When false, retryAfter hints how
// long the client should wait.
func (rl *rateLimiter) allow(ip, username string, consume bool) (allowed bool, retryAfter time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	if f, ok := rl.buckets[rl.key(ip, username)]; ok && now.Before(f.lockedUntil) {
		return false, f.lockedUntil.Sub(now)
	}

	b := rl.bucket(ip, now)
	b.tokens = refill(b.tokens, now, b.lastSeen)
	b.lastSeen = now
	if b.tokens < 1 {
		return false, rateLimitRefill
	}
	if consume {
		b.tokens--
	}
	return true, 0
}

// refill credits tokens for elapsed wall time, capped at capacity.
func refill(tokens float64, now, last time.Time) float64 {
	tokens += float64(now.Sub(last)) / float64(rateLimitRefill)
	return min(tokens, rateLimitCapacity)
}

// recordFailure notes a failed attempt for ip+username, returning the lockout
// duration and whether the threshold was just crossed.
func (rl *rateLimiter) recordFailure(ip, username string) (lockedFor time.Duration, atLimit bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	b := rl.bucket(rl.key(ip, username), now)
	b.lastSeen = now
	b.consecutive++
	if b.consecutive >= rateLimitFailureThreshold {
		b.lockedUntil = now.Add(rateLimitLockout)
		return rateLimitLockout, true
	}
	return 0, false
}

// recordSuccess clears consecutive failures after a valid credential.
func (rl *rateLimiter) recordSuccess(ip, username string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.buckets, rl.key(ip, username))
}

// proxiesOrDefault substitutes the loopback ranges for an unset proxy list.
func proxiesOrDefault(p []netip.Prefix) []netip.Prefix {
	if p != nil {
		return p
	}
	return []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
}

func (s *Server) trustedProxy(a netip.Addr) bool {
	for _, p := range s.trustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientIP is the caller address used for rate limiting. X-Forwarded-For is
// read only when the connection comes from a trusted proxy, since anyone can
// send the header; the rightmost hop that is not itself a trusted proxy is the
// client.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0 && s.trustedProxy(addr); i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		addr = hop.Unmap()
	}
	return addr.String()
}

// limitPublicAuth guards a public auth endpoint. It returns true to proceed;
// when false it has already written the 429 and the caller must return.
func (s *Server) limitPublicAuth(w http.ResponseWriter, r *http.Request, username string) bool {
	ip := s.clientIP(r)
	allowed, retryAfter := s.ratelimit.allow(ip, username, true)
	if allowed {
		return true
	}
	if retryAfter <= 0 {
		retryAfter = rateLimitRefill
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds()+1)))
	writeError(w, s.logger, requestIDOrEmpty(r), http.StatusTooManyRequests,
		CodeRateLimited, "Too many requests. Try again shortly.")
	return false
}

// acquireHashSlot waits for a free password-hashing slot. It returns false,
// with nothing to release, if the client gave up first.
func (s *Server) acquireHashSlot(r *http.Request) (release func(), ok bool) {
	select {
	case s.hashSlots <- struct{}{}:
		return func() { <-s.hashSlots }, true
	case <-r.Context().Done():
		return nil, false
	}
}
