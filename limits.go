package main

import (
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	visitorIdleTTL  = 10 * time.Minute
	visitorSweepInt = 1 * time.Minute
	maxVisitors     = 100000
)

type visitorEntry struct {
	limiter  *rate.Limiter
	lastSeen int64 // unix nanos, accessed atomically
}

type limiters struct {
	rpm        int
	noLimitIPs map[string]struct{} // concurrent read safe after init.
	visitors   map[string]*visitorEntry
	sync.RWMutex

	cleanupOnce sync.Once
	stopOnce    sync.Once
	stopCh      chan struct{}
}

func (ls *limiters) startCleanup() {
	ls.cleanupOnce.Do(func() {
		ls.stopCh = make(chan struct{})
		go func() {
			ticker := time.NewTicker(visitorSweepInt)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					ls.evictStale(time.Now().Add(-visitorIdleTTL))
				case <-ls.stopCh:
					return
				}
			}
		}()
	})
}

func (ls *limiters) stopCleanup() {
	ls.stopOnce.Do(func() {
		if ls.stopCh != nil {
			close(ls.stopCh)
		}
	})
}

func (ls *limiters) evictStale(cutoff time.Time) {
	cutoffNano := cutoff.UnixNano()
	ls.Lock()
	for ip, v := range ls.visitors {
		if atomic.LoadInt64(&v.lastSeen) < cutoffNano {
			delete(ls.visitors, ip)
		}
	}
	ls.Unlock()
}

func (ls *limiters) effectiveRPM() int {
	if ls.rpm > 0 {
		return ls.rpm
	}
	if requestsPerMinuteLimit > 0 {
		return requestsPerMinuteLimit
	}
	return 1000
}

func (ls *limiters) tryAddVisitor(ip string, now int64) (*rate.Limiter, bool) {
	ls.Lock()
	defer ls.Unlock()
	if v, exists := ls.visitors[ip]; exists {
		atomic.StoreInt64(&v.lastSeen, now)
		return v.limiter, false
	}
	if len(ls.visitors) >= maxVisitors {
		cutoff := time.Now().Add(-visitorIdleTTL).UnixNano()
		for k, v := range ls.visitors {
			if atomic.LoadInt64(&v.lastSeen) < cutoff {
				delete(ls.visitors, k)
			}
		}
		// If still over cap under a spoofed-IP flood, drop an arbitrary batch so memory stays bounded.
		if len(ls.visitors) >= maxVisitors {
			dropped := 0
			for k := range ls.visitors {
				delete(ls.visitors, k)
				dropped++
				if dropped >= maxVisitors/10 {
					break
				}
			}
		}
	}
	rpm := ls.effectiveRPM()
	limit := rate.Every(time.Minute / time.Duration(rpm))
	burst := rpm / 10
	if burst < 1 {
		burst = 1
	}
	limiter := rate.NewLimiter(limit, burst)
	ls.visitors[ip] = &visitorEntry{limiter: limiter, lastSeen: now}
	return limiter, true
}

func (ls *limiters) getVisitor(ip string) (*rate.Limiter, bool) {
	now := time.Now().UnixNano()
	ls.RLock()
	v, exists := ls.visitors[ip]
	if exists {
		atomic.StoreInt64(&v.lastSeen, now)
	}
	ls.RUnlock()
	if !exists {
		return ls.tryAddVisitor(ip, now)
	}
	return v.limiter, false
}

func (ls *limiters) AllowVisitor(r ModifiedRequest) (allowed, added bool) {
	if _, ok := ls.noLimitIPs[r.RemoteAddr]; ok {
		return true, false
	}
	limiter, added := ls.getVisitor(r.RemoteAddr)
	return limiter.Allow(), added
}
