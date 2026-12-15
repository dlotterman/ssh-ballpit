package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"decision\":\"approve\"}"}}]}`)
	}))
	defer small.Close()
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
	firstApproved := make(chan bool, 1)
	go func() {
		_, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -m")
		firstApproved <- safe && !hit
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first command never reached tier 1")
	}
	results, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -n")
	if !safe || hit || len(results) != 2 || results[1].Tier1 == nil || results[1].Tier1.Reason != tier1Busy {
		t.Fatalf("concurrent command did not escalate on a busy slot: %+v", results)
	}
	close(release)
	if !<-firstApproved {
		t.Fatal("first command was not approved")
	}
	if _, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -n"); !safe || !hit {
		t.Fatal("busy fallback's full approval was not cached")
	}
	if _, safe, hit := reviewer.check(ctx, "alice", "backend", "uname -m"); !safe || hit {
		t.Fatal("expected a fresh tier 1 decision after slot release")
	}
	if smallCalls.Load() != 2 || fullCalls.Load() != 1 {
		t.Fatalf("tier 1 calls=%d, full reviews=%d", smallCalls.Load(), fullCalls.Load())
	}
}
