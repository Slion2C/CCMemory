package httpapi

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

const (
	loginFailures    = 5
	loginWindow      = 5 * time.Minute
	loginCooldown    = 5 * time.Minute
	loginIdleTTL     = 10 * time.Minute
	loginMaxClients  = 4096
	loginGlobalRate  = 10.0
	loginGlobalBurst = 20.0
)

type loginFailure struct {
	at     time.Time
	factor string
}

type loginBucket struct {
	failures     []loginFailure
	inFlight     int
	blockedUntil time.Time
	lastSeen     time.Time
}

type loginLimiter struct {
	mu         sync.Mutex
	salt       [32]byte
	now        func() time.Time
	clients    map[string]*loginBucket
	tokens     float64
	lastRefill time.Time
	lastSweep  time.Time
}

func newLoginLimiter(now func() time.Time) (*loginLimiter, error) {
	if now == nil {
		now = time.Now
	}
	l := &loginLimiter{now: now, clients: make(map[string]*loginBucket), tokens: loginGlobalBurst}
	if _, err := rand.Read(l.salt[:]); err != nil {
		return nil, err
	}
	l.lastRefill = now()
	return l, nil
}

// reserve counts in-flight attempts before checking credentials. finish must be
// called exactly once; its own guard also makes accidental repeats harmless.
// A false countFailure (for a server-side error) does not penalize credentials.
func (l *loginLimiter) reserve(identity string, selectedFactor ...func() string) (finish func(success, countFailure bool), retry time.Duration) {
	mac := hmac.New(sha256.New, l.salt[:])
	_, _ = mac.Write([]byte(identity))
	key := hex.EncodeToString(mac.Sum(nil))
	l.mu.Lock()
	now := l.now()
	if elapsed := now.Sub(l.lastRefill); elapsed > 0 {
		l.tokens += elapsed.Seconds() * loginGlobalRate
		if l.tokens > loginGlobalBurst {
			l.tokens = loginGlobalBurst
		}
		l.lastRefill = now
	}
	if l.tokens < 1 {
		l.mu.Unlock()
		return nil, time.Second
	}
	l.tokens--
	if now.Sub(l.lastSweep) >= time.Minute || len(l.clients) >= loginMaxClients {
		for candidate, bucket := range l.clients {
			if bucket.inFlight == 0 && now.Sub(bucket.lastSeen) >= loginIdleTTL && !now.Before(bucket.blockedUntil) {
				delete(l.clients, candidate)
			}
		}
		l.lastSweep = now
	}
	bucket := l.clients[key]
	if bucket == nil {
		if len(l.clients) >= loginMaxClients {
			l.mu.Unlock()
			return nil, time.Second
		}
		bucket = &loginBucket{lastSeen: now}
		l.clients[key] = bucket
	}
	bucket.lastSeen = now
	if now.Before(bucket.blockedUntil) {
		retry = bucket.blockedUntil.Sub(now)
		l.mu.Unlock()
		return nil, retry
	}
	if !bucket.blockedUntil.IsZero() {
		// Hitting a blocked bucket never extends its deadline. Once expired,
		// it starts fresh even if a client kept retrying during the cooldown.
		bucket.blockedUntil = time.Time{}
		bucket.failures = nil
	}
	bucket.failures = recentLoginFailures(bucket.failures, now)
	if len(bucket.failures)+bucket.inFlight >= loginFailures {
		l.mu.Unlock()
		return nil, time.Second
	}
	bucket.inFlight++
	l.mu.Unlock()
	var once sync.Once
	return func(success, countFailure bool) {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			finished := l.now()
			bucket.inFlight--
			bucket.lastSeen = finished
			factor := "credential"
			if len(selectedFactor) != 0 {
				factor = "invalid"
				if value := selectedFactor[0](); value == "password" || value == "token" {
					factor = value
				}
			}
			if success {
				// A known member token must not clear failed administrator-password
				// guesses. Only successful use of the SAME factor resets its quota.
				recent := recentLoginFailures(bucket.failures, finished)
				kept := recent[:0]
				for _, failure := range recent {
					if failure.factor != factor {
						kept = append(kept, failure)
					}
				}
				bucket.failures = kept
				if len(bucket.failures) < loginFailures {
					bucket.blockedUntil = time.Time{}
				}
				return
			}
			if !countFailure {
				return
			}
			bucket.failures = append(recentLoginFailures(bucket.failures, finished), loginFailure{at: finished, factor: factor})
			if len(bucket.failures) >= loginFailures && !finished.Before(bucket.blockedUntil) {
				bucket.blockedUntil = finished.Add(loginCooldown)
			}
		})
	}, 0
}

func recentLoginFailures(failures []loginFailure, now time.Time) []loginFailure {
	kept := failures[:0]
	for _, failure := range failures {
		if now.Sub(failure.at) < loginWindow {
			kept = append(kept, failure)
		}
	}
	return kept
}

func (s *Server) loginLimit() (*loginLimiter, error) {
	s.loginLimitOnce.Do(func() {
		if s.loginLimits == nil {
			s.loginLimits, s.loginLimitErr = newLoginLimiter(nil)
		}
	})
	return s.loginLimits, s.loginLimitErr
}
