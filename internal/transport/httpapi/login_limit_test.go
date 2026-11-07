package httpapi

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Authored only for #65; not executed as part of this implementation.
func TestLoginLimitCooldownIsBoundedAndNotExtendedByRetries(t *testing.T) {
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	limiter, err := newLoginLimiter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < loginFailures; i++ {
		finish, retry := limiter.reserve("serve-user:person@example.test")
		if finish == nil || retry != 0 {
			t.Fatal("attempt refused before failure threshold")
		}
		finish(false, true)
	}
	finish, retry := limiter.reserve("serve-user:person@example.test")
	if finish != nil || retry != loginCooldown {
		t.Fatal("failure threshold did not establish cooldown")
	}
	other, _ := limiter.reserve("serve-user:other@example.test")
	if other == nil {
		t.Fatal("one user's failures blocked another identity")
	}
	other(true, false)
	for i := 0; i < 4; i++ {
		now = now.Add(time.Minute)
		if finish, _ := limiter.reserve("serve-user:person@example.test"); finish != nil {
			t.Fatal("blocked client was admitted")
		}
	}
	now = now.Add(time.Minute)
	finish, _ = limiter.reserve("serve-user:person@example.test")
	if finish == nil {
		t.Fatal("retries permanently extended the block")
	}
	finish(true, false)
	for key := range limiter.clients {
		if len(key) != 64 || strings.Contains(key, "person") || strings.Contains(key, "example") {
			t.Fatal("raw client identity was retained as a limiter key")
		}
	}
}

func TestLoginLimitUsesRollingFailureWindow(t *testing.T) {
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	limiter, err := newLoginLimiter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	failure := func() {
		t.Helper()
		finish, _ := limiter.reserve("client")
		if finish == nil {
			t.Fatal("rolling window admitted too few attempts")
		}
		finish(false, true)
	}
	failure()
	now = now.Add(4 * time.Minute)
	failure()
	now = now.Add(time.Minute + time.Second)
	// The initial failure expired, but the one at minute four must survive.
	for i := 0; i < 4; i++ {
		failure()
	}
	if finish, _ := limiter.reserve("client"); finish != nil {
		t.Fatal("recent failure was erased at a fixed-window boundary")
	}
}

func TestLoginLimitCountsConcurrentReservationsAndFinishesOnce(t *testing.T) {
	limiter, err := newLoginLimiter(nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var accepted []func(bool, bool)
	for i := 0; i < loginFailures+1; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			finish, _ := limiter.reserve("same-client")
			if finish != nil {
				mu.Lock()
				accepted = append(accepted, finish)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(accepted) != loginFailures {
		t.Fatal("in-flight attempts bypassed the client limit")
	}
	for _, finish := range accepted {
		finish(false, false) // Infrastructure errors do not count as wrong credentials.
		finish(false, true)  // Duplicate completion must not alter counters.
	}
	for _, bucket := range limiter.clients {
		if bucket.inFlight != 0 || len(bucket.failures) != 0 {
			t.Fatal("completion counted twice or infrastructure failure penalized login")
		}
	}
}

func TestLoginLimitGlobalBurstAndCapacityRecover(t *testing.T) {
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	limiter, err := newLoginLimiter(func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < int(loginGlobalBurst); i++ {
		finish, _ := limiter.reserve("different-client-" + strconv.Itoa(i))
		if finish == nil {
			t.Fatal("global burst unexpectedly reduced")
		}
		finish(true, false)
	}
	if finish, retry := limiter.reserve("next"); finish != nil || retry <= 0 {
		t.Fatal("global burst was not bounded")
	}
	now = now.Add(time.Second)
	finish, _ := limiter.reserve("next")
	if finish == nil {
		t.Fatal("global limit did not refill")
	}
	finish(true, false)
	limiter.clients = make(map[string]*loginBucket)
	for i := 0; i < loginMaxClients; i++ {
		limiter.clients[strconv.Itoa(i)] = &loginBucket{lastSeen: now, blockedUntil: now.Add(loginCooldown)}
	}
	if finish, _ := limiter.reserve("new-identity"); finish != nil || len(limiter.clients) != loginMaxClients {
		t.Fatal("capacity grew or evicted active cooldowns")
	}
	now = now.Add(loginIdleTTL + time.Second)
	finish, _ = limiter.reserve("new-identity")
	if finish == nil || len(limiter.clients) != 1 {
		t.Fatal("idle buckets were not reclaimed")
	}
	finish(true, false)
}
