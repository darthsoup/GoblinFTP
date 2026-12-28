package auth

import (
	"sync"
	"time"
)

// Outcome is how a reserved login attempt ended.
type Outcome int

const (
	// AttemptIncomplete never tested the credentials, so it charges only the IP.
	AttemptIncomplete Outcome = iota
	// AttemptRejected means the server refused the credentials.
	AttemptRejected
	// AttemptSucceeded clears the account's failures but never the IP's: a valid
	// login of one's own must not buy more guesses against other accounts.
	AttemptSucceeded
)

// Reserve counts an attempt as in flight for both keys until it is settled.
func (t *Throttle) Reserve(account, ip string, max int, cooldown time.Duration) (func(Outcome), bool) {
	t.mu.Lock()
	now := time.Now()
	for _, key := range []string{account, ip} {
		if e := t.entries[key]; e != nil && now.After(e.expiresAt) && e.inFlight == 0 {
			delete(t.entries, key)
		}
	}
	a, i := t.entries[account], t.entries[ip]
	for _, e := range []*throttleEntry{a, i} {
		if e != nil && now.After(e.expiresAt) {
			e.attempts = 0
		}
	}
	missing := 0
	if a == nil {
		missing++
	}
	if i == nil {
		missing++
	}
	if max < 1 || len(t.entries)+missing > maxThrottleEntries || (a != nil && a.attempts+a.inFlight >= max) || (i != nil && i.attempts+i.inFlight >= max*4) {
		t.mu.Unlock()
		return nil, false
	}
	if a == nil {
		a = &throttleEntry{}
		t.entries[account] = a
	}
	if i == nil {
		i = &throttleEntry{}
		t.entries[ip] = i
	}
	a.inFlight++
	i.inFlight++
	t.mu.Unlock()
	var once sync.Once
	return func(outcome Outcome) {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			a.inFlight--
			i.inFlight--
			expiresAt := time.Now().Add(cooldown)
			switch outcome {
			case AttemptSucceeded:
				a.attempts = 0
				return
			case AttemptRejected:
				a.attempts++
				a.expiresAt = expiresAt
			case AttemptIncomplete:
			}
			i.attempts++
			i.expiresAt = expiresAt
		})
	}, true
}

func (s *Store) Reserve(ip string, maxSessions, maxPerIP, maxConnecting, maxConnectingIP int, credits ...string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connecting == nil {
		s.connecting = make(map[string]int)
	}
	count, active, total := 0, 0, len(s.sessions)
	for id, sess := range s.sessions {
		if len(credits) > 0 && id == credits[0] {
			total--
			continue
		}
		if sess.GetString("clientIP") == ip {
			count++
		}
	}
	for _, n := range s.connecting {
		active += n
	}
	if total+active >= maxSessions || count+s.connecting[ip] >= maxPerIP || active >= maxConnecting || s.connecting[ip] >= maxConnectingIP {
		return nil, false
	}
	s.connecting[ip]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.connecting[ip]--
			if s.connecting[ip] == 0 {
				delete(s.connecting, ip)
			}
		})
	}, true
}

func (s *Store) SetExpiry(id string, expiry time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil {
		sess.ExpiresAt = expiry
		sess.hardExpiry = expiry
	}
}
