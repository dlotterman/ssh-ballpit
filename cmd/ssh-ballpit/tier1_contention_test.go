package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBusyFallbackCachesOnlyFullApproval(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var smallCalls, fullCalls atomic.Int32
	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if smallCalls.Add(1) == 1 {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": `{"decision":"approve"}`}}}})
	}))
	defer small.Close()
	releaseFirst := sync.OnceFunc(func() { close(release) })
	defer releaseFirst()
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fullCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": safeJSON}})
	}))
	defer full.Close()
	reviewer := newApprovalReviewer(Config{
		ReviewSeconds: 10,
		Tier1:         Tier1Config{Mode: "enforce", Endpoint: small.URL, Model: "small", TimeoutMS: 5000, MaxConcurrent: 1},
		Providers:     []Provider{{Name: "full", Kind: "ollama", Endpoint: full.URL, Model: "full", Threshold: 30}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type decision struct{ safe, hit bool }
	firstDecision := make(chan decision, 1)
	go func() {
		_, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -m")
		firstDecision <- decision{safe: safe, hit: hit}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first command never reached tier 1")
	}
	results, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -n")
	var busy bool
	for _, result := range results {
		if result.Tier1 != nil && result.Tier1.Reason == tier1Busy {
			busy = true
		}
	}
	if !safe || hit || len(results) != 2 || !busy {
		t.Fatalf("concurrent command did not escalate on a busy slot: %+v", results)
	}
	releaseFirst()
	if got := <-firstDecision; !got.safe || got.hit {
		t.Fatalf("first decision %+v, want approved cache miss", got)
	}
	if _, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -n"); !safe || !hit {
		t.Fatalf("busy fallback: got safe=%t hit=%t, want true, true", safe, hit)
	}
	if _, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -m"); !safe || hit {
		t.Fatalf("after slot release: got safe=%t hit=%t, want true, false", safe, hit)
	}
	if smallCalls.Load() != 2 || fullCalls.Load() != 1 {
		t.Fatalf("got tier1 calls=%d, full calls=%d, want 2, 1", smallCalls.Load(), fullCalls.Load())
	}
}
