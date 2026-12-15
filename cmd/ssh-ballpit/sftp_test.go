package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sftpTestBackend struct {
	bytes.Buffer
	requests []sftpPacket
	respond  func(sftpPacket) sftpPacket
}

func (b *sftpTestBackend) Write(data []byte) (int, error) {
	p, err := readSFTPPacket(bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	b.requests = append(b.requests, p)
	var response bytes.Buffer
	if err := writeSFTPPacket(&response, b.respond(p)); err != nil {
		return 0, err
	}
	b.Buffer.Write(response.Bytes())
	return len(data), nil
}
func testOpen(id uint32, name string, flags uint32) sftpPacket {
	data := append(sftpString(name), make([]byte, 8)...)
	binary.BigEndian.PutUint32(data[len(data)-8:], flags)
	return sftpPacket{kind: sftpOpen, id: id, data: data}
}
func testRead(id uint32, handle string) sftpPacket {
	data := append(sftpString(handle), make([]byte, 12)...)
	binary.BigEndian.PutUint32(data[len(data)-4:], 32768)
	return sftpPacket{kind: sftpRead, id: id, data: data}
}
func testStatus(p sftpPacket) uint32 {
	if p.kind != sftpStatus || len(p.data) < 4 {
		return 999
	}
	return binary.BigEndian.Uint32(p.data)
}
func TestSFTPReadOnlyAndHandles(t *testing.T) {
	backend := &sftpTestBackend{respond: func(p sftpPacket) sftpPacket {
		switch p.kind {
		case sftpOpen, sftpOpendir:
			return sftpPacket{kind: sftpHandle, id: p.id, data: sftpString("backend-private")}
		case sftpRead:
			return sftpPacket{kind: sftpData, id: p.id, data: sftpString("hello\x00binary")}
		case sftpClose:
			return sftpError(p.id, sftpOK)
		default:
			return sftpPacket{kind: sftpAttrs, id: p.id, data: make([]byte, 4)}
		}
	}}
	r := sftpRelay{backend: backend, config: Config{SFTP: SFTPConfig{MaxHandles: 1, Whitelist: FileRules{Prefixes: []string{"/shared"}}}}, handles: map[string]sftpOpenHandle{}}
	ctx := context.Background()
	t.Run("reject flags and mutations", func(t *testing.T) {
		for _, flags := range []uint32{0, 2, 3, 4, 8, 16, 32, 33, 65, 0xffffffff} {
			response, err := r.request(ctx, testOpen(1, "/shared/file", flags))
			if err != nil || testStatus(response) != sftpPermissionDenied {
				t.Fatalf("flags %d: %v %v", flags, response, err)
			}
		}
		for _, kind := range []byte{6, 9, 10, 13, 14, 15, 18, 20, 200, 255} {
			response, err := r.request(ctx, sftpPacket{kind: kind, id: 1, data: sftpString("/shared/file")})
			if err != nil || testStatus(response) != sftpUnsupported {
				t.Fatalf("mutation %d: %v %v", kind, response, err)
			}
		}
		if len(backend.requests) != 0 {
			t.Fatal("rejected requests reached backend")
		}
	})
	t.Run("opaque handles and capacity", func(t *testing.T) {
		response, err := r.request(ctx, testOpen(2, "/shared/file", 1))
		if err != nil || response.kind != sftpHandle {
			t.Fatal(response, err)
		}
		c := sftpCursor{data: response.data}
		handle := c.str()
		if handle == "backend-private" {
			t.Fatal("backend handle exposed")
		}
		response, err = r.request(ctx, testOpen(3, "/shared/other", sftpOpenRead))
		if err != nil || testStatus(response) != sftpFailure {
			t.Fatal("handle cap not enforced")
		}
		for range 2 {
			response, err = r.request(ctx, testRead(4, handle))
			if err != nil || response.kind != sftpData {
				t.Fatal(response, err)
			}
		}
		response, err = r.request(ctx, testRead(5, "backend-private"))
		if err != nil || testStatus(response) != sftpPermissionDenied {
			t.Fatal("guessed backend handle accepted")
		}
		response, err = r.request(ctx, sftpPacket{kind: sftpReaddir, id: 6, data: sftpString(handle)})
		if err != nil || testStatus(response) != sftpPermissionDenied {
			t.Fatal("file used as directory")
		}
		response, err = r.request(ctx, sftpPacket{kind: sftpClose, id: 7, data: sftpString(handle)})
		if err != nil || testStatus(response) != sftpOK {
			t.Fatal(response, err)
		}
		response, err = r.request(ctx, testRead(8, handle))
		if err != nil || testStatus(response) != sftpPermissionDenied {
			t.Fatal("closed handle accepted")
		}
	})
	t.Run("directory handle", func(t *testing.T) {
		response, err := r.request(ctx, sftpPacket{kind: sftpOpendir, id: 9, data: sftpString("/any-directory")})
		if err != nil || response.kind != sftpHandle {
			t.Fatal("metadata requires no review", response, err)
		}
		c := sftpCursor{data: response.data}
		handle := c.str()
		response, err = r.request(ctx, testRead(10, handle))
		if err != nil || testStatus(response) != sftpPermissionDenied {
			t.Fatal("directory used for reading")
		}
	})
}

func TestSFTPFrameBounds(t *testing.T) {
	for _, size := range []uint32{0, 4, maxSFTPPacket + 1, 0xffffffff} {
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], size)
		if _, err := readSFTPPacket(bytes.NewReader(header[:])); err == nil {
			t.Fatal("invalid length accepted")
		}
	}
	for _, data := range [][]byte{nil, {0, 0, 0, 255}, {0xff, 0xff, 0xff, 0xff}} {
		c := sftpCursor{data: data}
		c.str()
		if c.done() {
			t.Fatal("malformed string accepted")
		}
	}
	backend := &sftpTestBackend{respond: func(p sftpPacket) sftpPacket { return sftpPacket{sftpHandle, p.id + 1, sftpString("bad")} }}
	r := sftpRelay{backend: backend, config: Config{SFTP: SFTPConfig{MaxHandles: 1, Whitelist: FileRules{Prefixes: []string{"/"}}}}, handles: map[string]sftpOpenHandle{}}
	if _, err := r.request(context.Background(), testOpen(1, "/file", 1)); err == nil {
		t.Fatal("mismatched response ID accepted")
	}
}

// Launch the real OpenSSH SFTP engine behind an authenticated local SSH server.
// No system sshd configuration, users, or live credentials are needed.
func startSFTPTestGateway(t *testing.T, settings SFTPConfig, configure ...func(*Config)) (string, string, string, Config) {
	t.Helper()
	binary := os.Getenv("SSHBALLPIT_TEST_SFTP_SERVER")
	if binary == "" {
		binary = "/usr/lib/openssh/sftp-server"
	}
	if _, err := os.Stat(binary); err != nil {
		t.Skip("OpenSSH sftp-server unavailable; set SSHBALLPIT_TEST_SFTP_SERVER")
	}
	if _, err := exec.LookPath("scp"); err != nil {
		t.Skip("OpenSSH scp unavailable")
	}
	dir := t.TempDir()
	front := testKey(t, dir, "front")
	clientKey := testKey(t, dir, "client")
	backendKey := testKey(t, dir, "backend")
	host := testKey(t, dir, "backend-host")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	backendConfig := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "local" || !bytes.Equal(k.Marshal(), backendKey.PublicKey().Marshal()) {
			return nil, fmt.Errorf("incorrect backend identity")
		}
		return nil, nil
	}}
	backendConfig.AddHostKey(host)
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close() })
				defer stop()
				server, channels, requests, err := ssh.NewServerConn(conn, backendConfig)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				for incoming := range channels {
					ch, requests, err := incoming.Accept()
					if err != nil {
						return
					}
					for req := range requests {
						var payload struct{ Name string }
						if req.Type != "subsystem" || ssh.Unmarshal(req.Payload, &payload) != nil || payload.Name != "sftp-readonly" {
							req.Reply(false, nil)
							continue
						}
						req.Reply(true, nil)
						command := exec.CommandContext(ctx, binary, "-R")
						command.Stdin = ch
						command.Stdout = ch
						command.Stderr = io.Discard
						command.WaitDelay = time.Second
						command.Run()
						finish(ch, 0)
						break
					}
				}
			}()
		}
	}()
	backendAddress := listener.Addr().String()
	backendUser := "local"
	if sshd := os.Getenv("SSHBALLPIT_TEST_SSHD"); sshd != "" {
		listener.Close()
		backendAddress, backendUser = startRealTestSSHD(t, sshd, dir, backendKey)
	}
	os.WriteFile(filepath.Join(dir, "authorized"), ssh.MarshalAuthorizedKey(clientKey.PublicKey()), 0600)
	os.WriteFile(filepath.Join(dir, "backend-known"), []byte(knownhosts.Line([]string{backendAddress}, host.PublicKey())+"\n"), 0600)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	probe.Close()
	if err := settings.validate(); err != nil {
		t.Fatal(err)
	}
	config := Config{Listen: address, HostKey: filepath.Join(dir, "front"), AuthorizedKeys: filepath.Join(dir, "authorized"), Backend: backendAddress, BackendKey: filepath.Join(dir, "backend"), KnownHosts: filepath.Join(dir, "backend-known"), Users: map[string]User{"agent": {BackendUser: backendUser, Fingerprints: []string{ssh.FingerprintSHA256(clientKey.PublicKey())}}}, MaxConnections: 8, SessionSeconds: 1, ReviewSeconds: 1, SFTP: settings}
	for _, apply := range configure {
		apply(&config)
	}
	os.WriteFile(filepath.Join(dir, "front-known"), []byte(knownhosts.Line([]string{address}, front.PublicKey())+"\n"), 0600)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, config) }()
	t.Cleanup(func() {
		cancel()
		listener.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("gateway shutdown timeout")
		}
		workers.Wait()
	})
	ready := false
	for range 100 {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("gateway did not start")
	}
	return address, filepath.Join(dir, "client"), filepath.Join(dir, "front-known"), config
}

func TestOpenSSHSCPDownloads(t *testing.T) {
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared")
	os.Mkdir(shared, 0700)
	content := bytes.Repeat([]byte{0, 1, 2, 3, 255, 10}, 30000)
	source := filepath.Join(shared, "artifact.bin")
	os.WriteFile(source, content, 0600)
	secret := filepath.Join(shared, "secret")
	os.WriteFile(secret, []byte("denied"), 0600)
	settings := SFTPConfig{Enabled: true, BackendSubsystem: "sftp-readonly", Whitelist: FileRules{Prefixes: []string{shared}}, Blacklist: FileRules{Paths: []string{secret}}}
	address, key, known, _ := startSFTPTestGateway(t, settings)
	_, port, _ := net.SplitHostPort(address)
	run := func(args ...string) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		base := []string{"-F", "/dev/null", "-P", port, "-i", key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + known}
		output, err := exec.CommandContext(ctx, "scp", append(base, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, output)
		}
		return nil
	}
	target := filepath.Join(dir, "download")
	if err := run("agent@127.0.0.1:"+source, target); err != nil {
		t.Fatal(err)
	}
	actual, _ := os.ReadFile(target)
	if !bytes.Equal(actual, content) {
		t.Fatal("binary transfer differs")
	}
	if err := run("agent@127.0.0.1:"+secret, filepath.Join(dir, "denied")); err == nil {
		t.Fatal("blacklist bypass")
	}
	if err := run(source, "agent@127.0.0.1:"+filepath.Join(shared, "uploaded")); err == nil {
		t.Fatal("upload allowed")
	}
	if _, err := os.Stat(filepath.Join(shared, "uploaded")); !os.IsNotExist(err) {
		t.Fatal("upload created backend file")
	}
	if err := run("-O", "agent@127.0.0.1:"+source, filepath.Join(dir, "legacy")); err == nil {
		t.Fatal("legacy SCP accepted")
	}
	os.Remove(secret)
	os.Mkdir(filepath.Join(shared, "nested"), 0700)
	os.WriteFile(filepath.Join(shared, "nested", "small"), []byte("nested"), 0600)
	if err := run("-r", "agent@127.0.0.1:"+shared, filepath.Join(dir, "recursive")); err != nil {
		t.Fatal(err)
	}
	nested, _ := os.ReadFile(filepath.Join(dir, "recursive", "nested", "small"))
	if string(nested) != "nested" {
		t.Fatal("recursive download differs")
	}
}

func TestSFTPDeadlineAndUnsupportedExtensions(t *testing.T) {
	logs := captureLogs(t)
	address, key, known, config := startSFTPTestGateway(t, SFTPConfig{Enabled: true, BackendSubsystem: "sftp-readonly", SessionSeconds: 3})
	data, _ := os.ReadFile(key)
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := knownhosts.New(known)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: "agent", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: verify})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ch, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	go ssh.DiscardRequests(requests)
	for _, payload := range [][]byte{nil, ssh.Marshal(struct{ Name string }{"private-subsystem"})} {
		if ok, err := ch.SendRequest("subsystem", true, payload); err != nil || ok {
			t.Fatalf("invalid subsystem: got (%t, %v), want (false, nil)", ok, err)
		}
	}
	rejectionLogs := logs.String()
	if strings.Count(rejectionLogs, "unsupported_session_request") != 2 || strings.Contains(rejectionLogs, "private-subsystem") {
		t.Fatal("expected two redacted subsystem rejection logs")
	}
	ok, err := ch.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
	if err != nil || !ok {
		t.Fatal("subsystem rejected", err)
	}
	writeSFTPPacket(ch, sftpPacket{kind: sftpInit, id: 3})
	version, err := readSFTPPacket(ch)
	if err != nil || len(version.data) != 0 {
		t.Fatal("extensions advertised", err)
	}
	for _, extension := range []string{"copy-data", "hardlink@openssh.com", "unknown"} {
		writeSFTPPacket(ch, sftpPacket{200, 1, sftpString(extension)})
		response, err := readSFTPPacket(ch)
		if err != nil || testStatus(response) != sftpUnsupported {
			t.Fatal("extension did not return unsupported", err)
		}
	}
	// The ordinary exec timeout is one second. SFTP must remain alive beyond it.
	time.Sleep(time.Duration(config.SessionSeconds)*time.Second + 200*time.Millisecond)
	writeSFTPPacket(ch, sftpPacket{kind: sftpStat, id: 2, data: sftpString("/tmp")})
	response, err := readSFTPPacket(ch)
	if err != nil || response.kind != sftpAttrs {
		t.Fatal("SFTP inherited exec timeout", err)
	}
	ended := make(chan error, 1)
	go func() { _, err := readSFTPPacket(ch); ended <- err }()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("expected deadline closure")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("SFTP deadline did not close channel")
	}
}

func TestSFTPLoggingAndCleanupMetrics(t *testing.T) {
	logs := captureLogs(t)
	config := Config{SFTP: SFTPConfig{MaxHandles: 2, Whitelist: FileRules{Prefixes: []string{"/"}}}}
	config.metrics = newDaemonMetrics(config)
	backend := &sftpTestBackend{respond: func(p sftpPacket) sftpPacket {
		if p.kind == sftpInit {
			return sftpPacket{kind: sftpVersion, id: 3, data: sftpString("hardlink@openssh.com")}
		}
		return sftpPacket{kind: sftpHandle, id: p.id, data: sftpString("backend")}
	}}
	var requests bytes.Buffer
	writeSFTPPacket(&requests, sftpPacket{kind: sftpInit, id: 6})
	writeSFTPPacket(&requests, testOpen(1, "/private-name", 1))
	var output bytes.Buffer
	frontend := struct {
		io.Reader
		io.Writer
	}{&requests, &output}
	relay := sftpRelay{backend: backend, config: config, logger: slog.Default(), handles: map[string]sftpOpenHandle{}}
	if err := relay.run(context.Background(), frontend); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "/private-name") {
		t.Fatal("default logs disclosed file path")
	}
	families, err := config.metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "ssh_ballpit_sftp_handles_active" && family.Metric[0].Gauge.GetValue() != 0 {
			t.Fatal("handles gauge leaked after disconnect")
		}
	}
	relay.config.SFTP.LogFilePaths = true
	relay.recordOpen(1, "/explicit-path", "review_allowed")
	if !strings.Contains(logs.String(), "/explicit-path") {
		t.Fatal("opt-in path logging missing")
	}
}

func FuzzSFTPFrames(f *testing.F) {
	f.Add([]byte{0, 0, 0, 5, 1, 0, 0, 0, 3})
	f.Add([]byte{255, 255, 255, 255})
	f.Fuzz(func(t *testing.T, data []byte) {
		packet, err := readSFTPPacket(bytes.NewReader(data))
		if err != nil {
			return
		}
		validSFTPResponse(sftpOpen, packet, 32768)
		c := sftpCursor{data: packet.data}
		c.str()
		c.attrs()
	})
}

// Optional full-daemon test mode, using a private config and loopback port only.
// This never edits /etc/ssh or starts/stops the host's existing sshd.
func startRealTestSSHD(t *testing.T, binary, dir string, backendKey ssh.Signer) (string, string) {
	t.Helper()
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_, port, _ := net.SplitHostPort(address)
	probe.Close()
	authorized := filepath.Join(dir, "backend-authorized")
	if err := os.WriteFile(authorized, ssh.MarshalAuthorizedKey(backendKey.PublicKey()), 0600); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf(`ListenAddress 127.0.0.1
Port %s
HostKey %s
PidFile %s
AuthorizedKeysFile %s
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
PermitRootLogin prohibit-password
AllowUsers %s
Subsystem sftp-readonly internal-sftp -R
`, port, filepath.Join(dir, "backend-host"), filepath.Join(dir, "sshd.pid"), authorized, account.Username)
	configPath := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(configPath, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, binary, "-D", "-e", "-f", configPath)
	logFile, err := os.Create(filepath.Join(dir, "sshd.log"))
	if err != nil {
		t.Fatal(err)
	}
	command.Stdout = logFile
	command.Stderr = logFile
	if err := command.Start(); err != nil {
		cancel()
		logFile.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	t.Cleanup(func() { cancel(); <-done; logFile.Close() })
	for range 100 {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			return address, account.Username
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, _ := os.ReadFile(logFile.Name())
	t.Fatalf("private sshd did not start: %s", data)
	return "", ""
}

func TestSFTPReviewDisconnectAndExec(t *testing.T) {
	entered := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if calls.Add(1) == 1 {
			json.NewEncoder(w).Encode(map[string]any{"done": true, "message": map[string]string{"content": `{"offensive":false,"danger_score":0,"reasons":[],"destinations":[]}`}})
			return
		}
		entered <- struct{}{}
		<-r.Context().Done()
		cancelled <- struct{}{}
	}))
	defer provider.Close()
	source := filepath.Join(t.TempDir(), "reviewed")
	os.WriteFile(source, []byte("approved"), 0600)
	address, key, known, _ := startSFTPTestGateway(t, SFTPConfig{Enabled: true, BackendSubsystem: "sftp-readonly"}, func(c *Config) {
		c.ReviewSeconds = 10
		c.Providers = []Provider{{Name: "mock", Kind: "ollama", Model: "test", Endpoint: provider.URL, Threshold: 30}}
		c.commandRules.whitelist = []*regexp.Regexp{regexp.MustCompile(`\Acat\z`)}
	})
	data, _ := os.ReadFile(key)
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := knownhosts.New(known)
	if err != nil {
		t.Fatal(err)
	}
	connect := func() *ssh.Client {
		t.Helper()
		cl, err := ssh.Dial("tcp", address, &ssh.ClientConfig{User: "agent", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: verify})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	client := connect()
	defer client.Close()
	ch, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	go ssh.DiscardRequests(requests)
	ok, err := ch.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
	if err != nil || !ok {
		t.Fatal(err)
	}
	writeSFTPPacket(ch, sftpPacket{kind: sftpInit, id: 3, data: nil})
	if _, err := readSFTPPacket(ch); err != nil {
		t.Fatal(err)
	}
	writeSFTPPacket(ch, testOpen(1, source, 1))
	response, err := readSFTPPacket(ch)
	if err != nil || response.kind != sftpHandle {
		t.Fatal(response, err)
	}
	cursor := sftpCursor{data: response.data}
	handle := cursor.str()
	for range 2 {
		writeSFTPPacket(ch, testRead(2, handle))
		response, err := readSFTPPacket(ch)
		if err != nil || response.kind != sftpData {
			t.Fatal(response, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("reads caused repeat reviews")
	}
	writeSFTPPacket(ch, testOpen(3, source, 1))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("new open not reviewed")
	}
	client.Close()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("disconnect did not cancel review")
	}
	// With a real sshd, prove enabling SFTP did not turn exec stdin into a relay.
	if os.Getenv("SSHBALLPIT_TEST_SSHD") != "" {
		client = connect()
		defer client.Close()
		session, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		session.Stdin = strings.NewReader("unchecked stdin")
		output, err := session.Output("cat")
		if err != nil || len(output) != 0 {
			t.Fatalf("exec stdin was relayed: %q %v", output, err)
		}
	}
}

func TestSFTPFailedCloseEndsSession(t *testing.T) {
	backend := &sftpTestBackend{respond: func(p sftpPacket) sftpPacket { return sftpError(p.id, sftpFailure) }}
	relay := sftpRelay{backend: backend, handles: map[string]sftpOpenHandle{"frontend": {backend: "backend"}}}
	if _, err := relay.request(context.Background(), sftpPacket{kind: sftpClose, id: 1, data: sftpString("frontend")}); err == nil {
		t.Fatal("continued after ambiguous backend close")
	}
}

func TestSinglePathResponsesRequireOneName(t *testing.T) {
	empty := sftpPacket{kind: sftpName, data: make([]byte, 4)}
	for _, request := range []byte{sftpRealpath, sftpReadlink} {
		if validSFTPResponse(request, empty, 0) {
			t.Fatalf("request %d accepted empty NAME", request)
		}
	}
	if !validSFTPResponse(sftpReaddir, empty, 0) {
		t.Fatal("READDIR rejected empty NAME")
	}
}

func TestSFTPDuplicateBackendHandle(t *testing.T) {
	backend := &sftpTestBackend{respond: func(p sftpPacket) sftpPacket { return sftpPacket{kind: sftpHandle, id: p.id, data: sftpString("same")} }}
	relay := sftpRelay{backend: backend, config: Config{SFTP: SFTPConfig{MaxHandles: 2, Whitelist: FileRules{Paths: []string{"/file"}}}}, handles: make(map[string]sftpOpenHandle)}
	for _, id := range []uint32{7, 8} {
		response, err := relay.request(context.Background(), testOpen(id, "/file", sftpOpenRead))
		if id == 7 && (err != nil || response.id != id) {
			t.Fatalf("first open id=%d error=%v", response.id, err)
		}
		if id == 8 && err == nil {
			t.Fatal("duplicate backend handle accepted")
		}
	}
}
