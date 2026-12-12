package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"
)

const defaultApprovalCacheEntries = 10000

// One reviewer belongs to one daemon and its immutable startup configuration.
// The approval cache stores only hashes; recent decision history stores up to
// five approved and five rejected command texts per frontend/backend user.
type approvalReviewer struct {
	histories map[[2]string]recentHistory
	config    Config
	tier1     *tier1Approver
	mu        sync.Mutex
	entries   map[[32]byte]*list.Element
	recent    list.List
}

func newApprovalReviewer(config Config) *approvalReviewer {
	if config.ApprovalCacheEntries == 0 {
		config.ApprovalCacheEntries = defaultApprovalCacheEntries
	}
	return &approvalReviewer{config: config, tier1: newTier1Approver(config.Tier1), entries: make(map[[32]byte]*list.Element), histories: make(map[[2]string]recentHistory)}
}

func (r *approvalReviewer) check(ctx context.Context, user, backendUser, command string) (results []Result, safe, hit bool) {
	if ctx.Err() != nil {
		r.remember(user, backendUser, command, false, "review_error")
		return nil, false, false
	}
	// Length prefixes preserve boundaries and all bytes, including invalid UTF-8.
	var b []byte
	for _, value := range []string{user, backendUser, command} {
		b = binary.BigEndian.AppendUint64(b, uint64(len(value)))
		b = append(b, value...)
	}
	key := sha256.Sum256(b)
	if r.config.ApprovalCacheEntries > 0 {
		r.mu.Lock()
		entry := r.entries[key]
		if entry != nil {
			r.recent.MoveToFront(entry)
		}
		r.mu.Unlock()
		if entry != nil {
			if r.config.metrics != nil {
				r.config.metrics.cacheLookups.WithLabelValues("hit").Inc()
			}
			r.remember(user, backendUser, command, true, "approval_cache")
			return nil, true, true
		}
	}
	if r.config.metrics != nil {
		outcome := "miss"
		if r.config.ApprovalCacheEntries < 0 {
			outcome = "disabled"
		}
		r.config.metrics.cacheLookups.WithLabelValues(outcome).Inc()
	}
	// One deadline covers tier1 review and escalation, inside the session deadline.
	reviewSeconds := r.config.ReviewSeconds
	if reviewSeconds <= 0 {
		reviewSeconds = 30
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(reviewSeconds)*time.Second)
	defer cancel()
	var tier1 *Tier1Decision
	var shadow chan *Tier1Decision
	if r.tier1 != nil && r.tier1.config.Mode == "shadow" {
		// The advisory jury must not consume tier2's time before tier2 starts.
		shadow = make(chan *Tier1Decision, 1)
		go func() { shadow <- r.tier1.check(ctx, command) }()
	} else {
		tier1 = r.tier1.check(ctx, command)
	}
	if tier1 != nil && tier1.Mode == "enforce" && tier1.Decision == "approve" && ctx.Err() == nil {
		r.observeTier1(tier1, "skipped")
		r.remember(user, backendUser, command, true, "tier1")
		// Never cache a tier1 approval as a unanimous full-review approval.
		return []Result{{Name: "tier1", Tier1: tier1, Safe: true}}, true, false
	}
	results, safe = reviewWithHistory(ctx, r.config, backendUser, command, r.historySnapshot(user, backendUser))
	if shadow != nil {
		tier1 = <-shadow
	}
	if ctx.Err() != nil {
		safe = false
	}
	if tier1 != nil {
		outcome := "error"
		if safe {
			outcome = "approved"
		} else if hasDenyVerdict(results) {
			outcome = "denied"
		}
		r.observeTier1(tier1, outcome)
		results = append(results, Result{Name: "tier1", Tier1: tier1})
	}
	if safe && ctx.Err() == nil && r.config.ApprovalCacheEntries > 0 {
		r.mu.Lock()
		if entry := r.entries[key]; entry != nil {
			r.recent.MoveToFront(entry)
		} else {
			r.entries[key] = r.recent.PushFront(key)
			if r.recent.Len() > r.config.ApprovalCacheEntries {
				old := r.recent.Back()
				delete(r.entries, old.Value.([32]byte))
				r.recent.Remove(old)
			}
		}
		if r.config.metrics != nil {
			r.config.metrics.cacheEntries.Set(float64(r.recent.Len()))
		}
		r.mu.Unlock()
	}
	source := "reviewers"
	if !safe && !hasDenyVerdict(results) {
		source = "review_error"
	}
	r.remember(user, backendUser, command, safe, source)
	return results, safe, false
}

func (r *approvalReviewer) observeTier1(d *Tier1Decision, full string) {
	if r.config.metrics != nil {
		r.config.metrics.tier1Decisions.WithLabelValues(d.Mode, d.Decision, d.Reason, full).Inc()
		r.config.metrics.tier1Duration.Observe(float64(d.DurationMS) / 1000)
	}
}
