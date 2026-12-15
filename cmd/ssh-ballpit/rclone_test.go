package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise a real rclone SFTP client, including its connection pool and
// pipelined reads. All remote files belong to the throwaway backend fixture.
func TestRcloneSFTPDownloads(t *testing.T) {
	binary := os.Getenv("SSHBALLPIT_TEST_RCLONE")
	if binary == "" {
		binary = "rclone"
	}
	executable, err := exec.LookPath(binary)
	if err != nil {
		t.Skip("rclone unavailable; set SSHBALLPIT_TEST_RCLONE")
	}
	version, err := exec.Command(executable, "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Log(strings.SplitN(string(version), "\n", 2)[0])
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	if err := os.MkdirAll(filepath.Join(shared, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte{0, 1, 2, 255, 10}, 250000)
	files := map[string][]byte{"large.bin": content, "second.bin": content[:123456], "nested/report.txt": []byte("report\n"), "space in name.txt": []byte("spaces")}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(shared, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reviewed := filepath.Join(root, "reviewed.txt")
	denied := filepath.Join(root, "blacklisted.txt")
	modelDenied := filepath.Join(root, "model-denied.txt")
	for _, name := range []string{reviewed, denied, modelDenied} {
		if err := os.WriteFile(name, []byte("fixture content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var reviews atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reviews.Add(1)
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if len(body.Messages) != 2 {
			t.Error("unexpected reviewer payload")
			w.WriteHeader(400)
			return
		}
		var payload struct {
			Path string `json:"requested_path"`
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &payload); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		score := 0
		if payload.Path == modelDenied {
			score = 90
		}
		verdict := fmt.Sprintf(`{"offensive":false,"danger_score":%d,"reasons":[],"destinations":[]}`, score)
		json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": verdict}})
	}))
	defer provider.Close()
	address, key, known, _ := startSFTPTestGateway(t, SFTPConfig{Enabled: true, BackendSubsystem: "sftp-readonly", Whitelist: FileRules{Prefixes: []string{shared}}, Blacklist: FileRules{Paths: []string{denied}}}, func(c *Config) {
		c.MaxConnections = 32
		c.SessionSeconds = 10
		c.Providers = []Provider{{Name: "mock", Kind: "ollama", Model: "test", Endpoint: provider.URL, Threshold: 30}}
	})
	host, port, _ := net.SplitHostPort(address)
	config := fmt.Sprintf(`[ballpit]
type = sftp
host = %s
port = %s
user = agent
key_file = %s
known_hosts_file = %s
shell_type = none
disable_hashcheck = true
`, host, port, key, known)
	configPath := filepath.Join(root, "rclone.conf")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		base := []string{"--config", configPath, "--retries", "1", "--low-level-retries", "1", "--contimeout", "5s", "--timeout", "10s", "--transfers", "4", "--checkers", "4"}
		command := exec.CommandContext(ctx, executable, append(base, args...)...)
		// Avoid inheriting unrelated remotes or authentication from the operator.
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "RCLONE_") && !strings.HasPrefix(value, "SSH_AUTH_SOCK=") {
				command.Env = append(command.Env, value)
			}
		}
		return command.CombinedOutput()
	}
	t.Run("metadata", func(t *testing.T) {
		output, err := run("lsjson", "ballpit:"+root, "--recursive")
		if err != nil {
			t.Fatalf("listing: %v\n%s", err, output)
		}
		for _, name := range []string{"shared/nested/report.txt", "blacklisted.txt", "model-denied.txt"} {
			if !bytes.Contains(output, []byte(name)) {
				t.Errorf("listing missing %s", name)
			}
		}
		if reviews.Load() != 0 {
			t.Fatal("metadata called reviewers")
		}
	})
	t.Run("parallel_downloads", func(t *testing.T) {
		destination := filepath.Join(root, "download")
		output, err := run("copy", "--sftp-chunk-size", "128Ki", "ballpit:"+shared, destination)
		if err != nil {
			t.Fatalf("copy: %v\n%s", err, output)
		}
		for name, want := range files {
			got, err := os.ReadFile(filepath.Join(destination, name))
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("download differs: %s: %v", name, err)
			}
		}
		if reviews.Load() != 0 {
			t.Fatal("whitelist called reviewers")
		}
	})
	t.Run("alias_in_shared_directory", func(t *testing.T) {
		alias := filepath.Join(shared, "alias")
		if err := os.Symlink(denied, alias); err != nil {
			t.Fatal(err)
		}
		before := reviews.Load()
		output, err := run("cat", "ballpit:"+alias)
		if err != nil || string(output) != "fixture content" || before != reviews.Load() {
			t.Fatalf("requested alias policy: %v %q", err, output)
		}
	})
	t.Run("reviewed_download", func(t *testing.T) {
		before := reviews.Load()
		destination := filepath.Join(root, "reviewed-download")
		output, err := run("copyto", "ballpit:"+reviewed, destination)
		if err != nil {
			t.Fatalf("reviewed copy: %v\n%s", err, output)
		}
		got, err := os.ReadFile(destination)
		if err != nil || string(got) != "fixture content" {
			t.Fatal("reviewed content differs", err)
		}
		if reviews.Load()-before != 1 {
			t.Fatalf("wanted one review, got %d", reviews.Load()-before)
		}
	})
	t.Run("blacklist", func(t *testing.T) {
		before := reviews.Load()
		output, err := run("copyto", "ballpit:"+denied, filepath.Join(root, "denied-download"))
		if err == nil {
			t.Fatalf("blacklist download succeeded: %s", output)
		}
		if reviews.Load() != before {
			t.Fatal("blacklist called reviewers")
		}
	})
	t.Run("model_denial", func(t *testing.T) {
		before := reviews.Load()
		output, err := run("copyto", "ballpit:"+modelDenied, filepath.Join(root, "model-denied-download"))
		if err == nil {
			t.Fatalf("model-denied download succeeded: %s", output)
		}
		if reviews.Load() <= before {
			t.Fatal("unmatched file was not reviewed")
		}
	})
	t.Run("upload", func(t *testing.T) {
		target := filepath.Join(shared, "uploaded.txt")
		output, err := run("copyto", reviewed, "ballpit:"+target)
		if err == nil {
			t.Fatalf("upload succeeded: %s", output)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatal("upload created backend file")
		}
	})
	t.Run("delete", func(t *testing.T) {
		target := filepath.Join(shared, "space in name.txt")
		output, err := run("deletefile", "ballpit:"+target)
		if err == nil {
			t.Fatalf("delete succeeded: %s", output)
		}
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, files["space in name.txt"]) {
			t.Fatal("delete changed backend file", err)
		}
	})
}
