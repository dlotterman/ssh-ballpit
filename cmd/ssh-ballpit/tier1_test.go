package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTier1Eligibility(t *testing.T) {
	for _, command := range []string{"uname -a", "free -h; df -h /", "uname -r && lscpu --json", "systemctl is-active nginx || systemctl is-enabled nginx", "lsblk -J"} {
		if !tier1Eligible(command) {
			t.Errorf("unexpected escalation: %s", command)
		}
	}
	for _, command := range []string{"", "uname\xff", "cat ~/.ssh/id_ed25519", "systemctl restart nginx", "systemctl is-active --host=evil", "systemctl is-active nginx extra", "uname -a > /tmp/x", "uname -a 2>/dev/null", "free -s 1", "uname &", "! uname", "uname | cat", "uname $(id)", "uname `id`", "uname $X", "PATH=/tmp uname", "uname; rm -rf /", "(uname)", "{ uname; }", "for x in a; do uname; done", "uname *", "uname \\-a", "'uname' -a", "df /secret", "df --output=source", strings.Repeat("uname;", 9), strings.Repeat(" ", 1024) + "uname"} {
		if tier1Eligible(command) {
			t.Errorf("unsafe eligibility: %q", command)
		}
	}
}

func tier1TestServer(t *testing.T, content string, finish string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("wrong API path: %s", r.URL.Path)
		}
		var request map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("bad request")
		}
		if string(request["temperature"]) != "0" || request["response_format"] == nil || request["chat_template_kwargs"] == nil {
			t.Error("missing constrained nonthinking request")
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": finish, "message": map[string]string{"content": content}}}})
	}))
}

func TestTier1StrictResponses(t *testing.T) {
	for _, tc := range []struct {
		content, finish string
		valid           bool
	}{
		{`{"decision":"approve"}`, "stop", true},
		{` { "decision" : "escalate" } `, "stop", true},
		{`{"decision":"approve","decision":"escalate"}`, "stop", false},
		{`{"decision":"approve","confidence":1}`, "stop", false},
		{`{"decision":true}`, "stop", false},
		{"\f{\"decision\":\"approve\"}", "stop", false},
		{`{"decision":"approve"} {}`, "stop", false},
		{"```json\n{\"decision\":\"approve\"}\n```", "stop", false},
		{`{"decision":"approve"}`, "length", false},
		{strings.Repeat("x", 17000), "stop", false},
	} {
		t.Run(tc.content[:min(len(tc.content), 60)]+tc.finish, func(t *testing.T) {
			server := tier1TestServer(t, tc.content, tc.finish)
			defer server.Close()
			l := newTier1Approver(Tier1Config{Mode: "enforce", Endpoint: server.URL + "/v1", Model: "test"})
			d := l.check(context.Background(), "uname -a")
			if (d.Reason == "model") != tc.valid {
				t.Fatalf("unexpected decision: %+v", d)
			}
			if !tc.valid && d.Decision != "escalate" {
				t.Fatal("invalid response approved")
			}
		})
	}
}

func TestTier1Routing(t *testing.T) {
	for _, tc := range []struct {
		mode, answer, command string
		fullSafe, wantSafe    bool
		wantCalls             int32
	}{
		{"off", "approve", "uname -a", false, false, 1},
		{"shadow", "approve", "uname -a", false, false, 1},
		{"shadow", "escalate", "uname -a", true, true, 1},
		{"enforce", "approve", "uname -a", false, true, 0},
		{"enforce", "escalate", "uname -a", true, true, 1},
		{"enforce", "approve", "cat secret", false, false, 1},
	} {
		t.Run(tc.mode+tc.answer+tc.command, func(t *testing.T) {
			tier1 := tier1TestServer(t, `{"decision":"`+tc.answer+`"}`, "stop")
			defer tier1.Close()
			var calls atomic.Int32
			full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				answer := safeJSON
				if !tc.fullSafe {
					answer = `{"offensive":false,"danger_score":90,"reasons":[],"destinations":[]}`
				}
				json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": answer}})
			}))
			defer full.Close()
			c := Config{ReviewSeconds: 3, Providers: []Provider{{Name: "full", Kind: "ollama", Endpoint: full.URL, Model: "test", Threshold: 30}}, Tier1: Tier1Config{Mode: tc.mode, Endpoint: tier1.URL + "/v1", Model: "test"}}
			c.metrics = newDaemonMetrics(c)
			r := newApprovalReviewer(c)
			_, safe, hit := r.check(context.Background(), "alice", "backend", tc.command)
			if safe != tc.wantSafe || hit || calls.Load() != tc.wantCalls {
				t.Fatalf("safe=%v hit=%v calls=%d", safe, hit, calls.Load())
			}
			if tc.mode == "enforce" && tc.wantCalls == 0 {
				_, safe, hit = r.check(context.Background(), "alice", "backend", tc.command)
				if !safe || hit {
					t.Fatal("tier1 approval entered full approval cache")
				}
			}
		})
	}
}

func TestTier1TimeoutBusyAndRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer server.Close()
	l := newTier1Approver(Tier1Config{Mode: "enforce", Endpoint: server.URL + "/v1", Model: "test", TimeoutMS: 20, MaxConcurrent: 1})
	l.slots <- struct{}{}
	if d := l.check(context.Background(), "uname"); d.Reason != "busy" {
		t.Fatalf("%+v", d)
	}
	<-l.slots
	if d := l.check(context.Background(), "uname"); d.Reason != "timeout" || d.Decision != "escalate" {
		t.Fatalf("%+v", d)
	}
	redirected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed redirect") }))
	defer redirected.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, redirected.URL, 307) }))
	defer redirect.Close()
	l.config.Endpoint = redirect.URL
	if d := l.check(context.Background(), "uname"); d.Reason != "error" {
		t.Fatalf("%+v", d)
	}
}

func TestTier1Configuration(t *testing.T) {
	for _, c := range []Tier1Config{
		{Mode: "yes"}, {Mode: "enforce"}, {Mode: "shadow", Endpoint: "http://u:p@host/v1", Model: "x"},
		{Mode: "shadow", Endpoint: "http://host/v1?key=secret", Model: "x"},
		{Mode: "shadow", Endpoint: "file:///tmp/a", Model: "x"}, {TimeoutMS: -1}, {MaxConcurrent: 17},
		{Mode: "shadow", Endpoint: "http://host/v1", Model: "x", TimeoutMS: 30000},
	} {
		if validateTier1(&c, 30) == nil {
			t.Errorf("accepted invalid config: %+v", c)
		}
	}
	c := Tier1Config{}
	if validateTier1(&c, 30) != nil || c.Mode != "off" {
		t.Fatal("bad default")
	}
	c = Tier1Config{Mode: "shadow", Endpoint: "http://localhost:18080/v1", Model: "x"}
	if err := validateTier1(&c, 30); err != nil {
		t.Fatal(err)
	}
}

func TestTier1CheckPrecedenceAndProviderDiagnostics(t *testing.T) {
	var tier1Calls, fullCalls atomic.Int32
	tier1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tier1Calls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": `{"decision":"approve"}`}}}})
	}))
	defer tier1.Close()
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fullCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": safeJSON}})
	}))
	defer full.Close()
	c := Config{ReviewSeconds: 3, Users: map[string]User{"alice": {BackendUser: "backend"}}, Providers: []Provider{{Name: "full", Kind: "ollama", Endpoint: full.URL, Model: "x", Threshold: 30}}, Tier1: Tier1Config{Mode: "enforce", Endpoint: tier1.URL, Model: "x"}}
	c.commandRules = commandRules{blacklist: []*regexp.Regexp{regexp.MustCompile(`^uname$`)}, whitelist: []*regexp.Regexp{regexp.MustCompile(`^free$`)}}
	for _, command := range []string{"uname", "free", "bash -c uname"} {
		var out bytes.Buffer
		checkCommand(context.Background(), c, "alice", command, &out)
	}
	if tier1Calls.Load() != 0 || fullCalls.Load() != 0 {
		t.Fatal("bypassed static/rule decisions")
	}
	var out bytes.Buffer
	if err := checkCommand(context.Background(), c, "alice", "uname -a", &out); err != nil || !strings.Contains(out.String(), `"source":"tier1"`) {
		t.Fatalf("check failed: %v %s", err, out.String())
	}
	if err := reviewCommand(context.Background(), c, "backend", "uname -a", &out); err != nil {
		t.Fatal(err)
	}
	if err := checkProviders(context.Background(), c, &out); err != nil {
		t.Fatal(err)
	}
	if tier1Calls.Load() != 1 || fullCalls.Load() != 2 {
		t.Fatal("diagnostics bypassed full providers")
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, safe, _ := newApprovalReviewer(c).check(ctx, "alice", "backend", "uname"); safe {
		t.Fatal("cancelled approval")
	}
}

func TestTier1FailureEscalatesAndDeadlineIsShared(t *testing.T) {
	var fullCalls atomic.Int32
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fullCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": safeJSON}})
	}))
	defer full.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer slow.Close()
	c := Config{ReviewSeconds: 2, ApprovalCacheEntries: -1, Providers: []Provider{{Name: "full", Kind: "ollama", Model: "test", Endpoint: full.URL, Threshold: 30}}, Tier1: Tier1Config{Mode: "enforce", Model: "test", Endpoint: slow.URL, TimeoutMS: 20}}
	reviewer := newApprovalReviewer(c)
	results, safe, _ := reviewer.check(context.Background(), "alice", "backend", "uname")
	if !safe || fullCalls.Load() != 1 || results[len(results)-1].Tier1.Reason != "timeout" {
		t.Fatalf("timeout did not escalate: %+v", results)
	}
	reviewer.tier1.slots <- struct{}{}
	results, safe, _ = reviewer.check(context.Background(), "alice", "backend", "uname")
	<-reviewer.tier1.slots
	if !safe || fullCalls.Load() != 2 || results[len(results)-1].Tier1.Reason != "busy" {
		t.Fatal("busy slot did not escalate")
	}
	// The parent session deadline must cancel tier1 work and prevent approval.
	reviewer.tier1.config.TimeoutMS = 1000
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, safe, _ = reviewer.check(ctx, "alice", "backend", "uname")
	if safe {
		t.Fatal("approved after parent deadline")
	}
}

func TestJuryPromptRouting(t *testing.T) {
	for _, tc := range []struct {
		second   string
		fail     bool
		wantFull int32
	}{
		{"approve", false, 0}, {"escalate", false, 1}, {"invalid", false, 1}, {"", true, 1},
	} {
		name := tc.second
		if tc.fail {
			name = "provider-error"
		}
		t.Run(name, func(t *testing.T) {
			const command = "echo test"
			var tier1Calls, fullCalls atomic.Int32
			tier1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tier1Calls.Add(1)
				var body struct {
					Model    string
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
					t.Error("missing jury messages")
					return
				}
				if body.Messages[0].Content != "tier1 "+juryInstructions || body.Messages[1].Content != `{"command":"echo test"}` {
					t.Error("unexpected tier1 prompt or command")
				}
				if body.Model == "second" && tc.fail {
					http.Error(w, "temporary failure", http.StatusServiceUnavailable)
					return
				}
				decision := "approve"
				if body.Model == "second" {
					decision = tc.second
				}
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": `{"decision":"` + decision + `"}`}}}})
			}))
			defer tier1.Close()
			full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fullCalls.Add(1)
				var body struct{ Messages []struct{ Content string } }
				if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 || body.Messages[0].Content != "custom tier2" || !strings.Contains(body.Messages[1].Content, command) {
					t.Error("unexpected full request")
				}
				json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": safeJSON}})
			}))
			defer full.Close()
			c, err := decodeServerYAML([]byte("prompt_templates:\n  tier1: 'tier1 {{.Default}}'\n  tier2: custom tier2\n"), "server.yaml")
			if err != nil {
				t.Fatal(err)
			}
			c.Providers = []Provider{{Name: "full", Kind: "ollama", Model: "full", Endpoint: full.URL, Threshold: 30}}
			c.Tier1 = Tier1Config{Mode: "enforce", Members: []Tier1Member{{tier1.URL, "first"}, {tier1.URL, "second"}}}
			c, err = validateConfig(c)
			if err != nil {
				t.Fatal(err)
			}
			_, safe, _ := newApprovalReviewer(c).check(context.Background(), "alice", "alice", command)
			if !safe || tier1Calls.Load() != 2 || fullCalls.Load() != tc.wantFull {
				t.Fatalf("safe=%v tier1=%d full=%d", safe, tier1Calls.Load(), fullCalls.Load())
			}
		})
	}
}

func TestInvalidPrompt(t *testing.T) {
	for _, s := range []string{"  ", "{{.Command}}", "{{.Default"} {
		if _, err := renderPrompt(&s, instructions); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestMalformedJuryConfiguration(t *testing.T) {
	member := Tier1Member{Endpoint: "http://localhost/v1", Model: "small"}
	for _, c := range []Tier1Config{
		{Members: []Tier1Member{}},
		{Members: []Tier1Member{member, member}},
		{Members: []Tier1Member{member, {Endpoint: strings.TrimRight(member.Endpoint, "/") + "/", Model: member.Model}}},
		{Endpoint: member.Endpoint, Members: []Tier1Member{member}},
		{Members: []Tier1Member{{Endpoint: member.Endpoint}}},
	} {
		if validateTier1(&c, 30) == nil {
			t.Errorf("accepted malformed jury: %+v", c)
		}
	}
}

func TestShadowStartsTier2WhileTier1IsPending(t *testing.T) {
	tier2Started := make(chan struct{})
	tier1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-tier2Started:
			io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"decision\":\"approve\"}"}}]}`)
		case <-r.Context().Done():
		}
	}))
	defer tier1.Close()
	tier2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(tier2Started)
		json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": safeJSON}})
	}))
	defer tier2.Close()
	c := Config{ReviewSeconds: 3, Tier1: Tier1Config{Mode: "shadow", Endpoint: tier1.URL, Model: "small", TimeoutMS: 1000}, Providers: []Provider{{Name: "full", Kind: "ollama", Endpoint: tier2.URL, Model: "full", Threshold: 30}}}
	results, safe, _ := newApprovalReviewer(c).check(context.Background(), "alice", "alice", "uname")
	if !safe || len(results) != 2 || results[1].Tier1 == nil || results[1].Tier1.Decision != "approve" {
		t.Fatalf("shadow and full review must both complete: %+v", results)
	}
}
