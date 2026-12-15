package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

func serve(ctx context.Context, config Config) error {
	ctx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()
	config.metrics = newDaemonMetrics(config)
	logStartupConfig(config)
	if err := ensureHostKey(config.HostKey); err != nil {
		return err
	}
	conf, err := serverConfig(config)
	if err != nil {
		return err
	}
	identity, err := loadSigner(config.BackendKey)
	if err != nil {
		return err
	}
	verify, err := backendHostKeys(config)
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(config.Backend)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("backend must be a literal loopback address")
	}
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		slog.Error("ssh listen failed", "listen_addr", config.Listen, "reason", connectionReason(err))
		return err
	}
	defer listener.Close()
	stopMetrics, err := startMetrics(config.MetricsListen, config.metrics, cancelServer)
	if err != nil {
		return err
	}
	defer stopMetrics()
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	slots := make(chan struct{}, config.MaxConnections)
	reviewer := newApprovalReviewer(config)
	var wg sync.WaitGroup
	defer wg.Wait()
	slog.Info("listening", "address", listener.Addr().String())
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Error("ssh accept failed", "listen_addr", config.Listen, "reason", connectionReason(err))
			return err
		}
		config.metrics.connections.Inc()
		select {
		case slots <- struct{}{}:
		default:
			config.metrics.connectionRejections.Inc()
			slog.Warn("ssh connection rejected", "remote_addr", conn.RemoteAddr().String(), "reason", "connection_limit_reached", "max_connections", config.MaxConnections)
			conn.Close()
			continue
		}
		wg.Add(1)
		config.metrics.activeConnections.Inc()
		go func() {
			defer config.metrics.activeConnections.Dec()
			defer wg.Done()
			defer func() { <-slots }()
			defer conn.Close()
			handleConnection(ctx, config, conn, conf, identity, verify, reviewer)
		}()
	}
}

// handleConnection completes authentication and permits one command session.
// The caller owns connection accounting and closes the underlying TCP connection.
func handleConnection(ctx context.Context, config Config, conn net.Conn, sshConfig *ssh.ServerConfig, identity ssh.Signer, verify ssh.HostKeyCallback, reviewer *approvalReviewer) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	logger := slog.Default().With("remote_addr", conn.RemoteAddr().String(), "local_addr", conn.LocalAddr().String())
	s, chans, reqs, err := ssh.NewServerConn(conn, sshConfig)
	if err != nil {
		if ctx.Err() == nil {
			config.metrics.handshakeFailures.Inc()
			logger.Warn("ssh handshake failed", "reason", connectionReason(err), "error_type", fmt.Sprintf("%T", err))
		}
		return
	}
	logger = logger.With("user", s.User(), "fingerprint", s.Permissions.Extensions["fingerprint"])
	if s.Permissions.Extensions["key_policy_bypassed"] == "true" {
		config.metrics.keyBypasses.Inc()
		logger.Error("ssh untrusted key accepted", "accept_all_keys", true, "signature_verified", true,
			"backend_user", s.Permissions.Extensions["backend_user"],
			"reason", s.Permissions.Extensions["key_rejection_reason"],
			"authorized_key", s.Permissions.Extensions["authorized_key"])
	}
	defer s.Close()
	sessionDeadline := time.Now().Add(time.Duration(config.SessionSeconds) * time.Second)
	conn.SetDeadline(sessionDeadline)
	sessionCtx, cancel := context.WithCancelCause(ctx)
	sessionTimer := time.AfterFunc(time.Duration(config.SessionSeconds)*time.Second, func() { cancel(context.DeadlineExceeded) })
	defer sessionTimer.Stop()
	defer cancel(nil)
	go func() {
		err := s.Wait()
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			cancel(context.DeadlineExceeded)
			return
		}
		cancel(nil)
	}()
	go ssh.DiscardRequests(reqs)
	used := false
	sftpSession := false
	for ch := range chans {
		if ch.ChannelType() != "session" || used {
			config.metrics.protocolRejections.WithLabelValues("channel").Inc()
			logger.Warn("ssh channel rejected", "channel_type", ch.ChannelType(), "reason", "only_one_session_allowed")
			ch.Reject(ssh.Prohibited, "only one session is supported")
			continue
		}
		used = true
		channel, requests, err := ch.Accept()
		if err != nil {
			logger.Warn("ssh channel accept failed", "reason", connectionReason(err))
			continue
		}
		session := gatewaySession{config: config, user: s.User(), backendUser: s.Permissions.Extensions["backend_user"], identity: identity, verify: verify, logger: logger, reviewer: reviewer}
		session.handle(sessionCtx, channel, requests, func() {
			sftpSession = true
			sessionTimer.Reset(time.Duration(config.SFTP.SessionSeconds) * time.Second)
			sessionDeadline = time.Now().Add(time.Duration(config.SFTP.SessionSeconds) * time.Second)
			conn.SetDeadline(sessionDeadline)
		})
		if sftpSession {
			// OpenSSH sends a transport disconnect after receiving the channel close.
			// Closing TCP immediately races that write and can make a successful scp
			// report "Broken pipe". Allow a bounded exchange, rejecting extra channels.
			deadline := time.Now().Add(time.Second)
			if sessionDeadline.Before(deadline) {
				deadline = sessionDeadline
			}
			conn.SetDeadline(deadline)
			continue
		}
		s.Close()
	}
}

func finish(ch ssh.Channel, code uint32) {
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
	ch.Close()
}

type gatewaySession struct {
	config            Config
	user, backendUser string
	identity          ssh.Signer
	verify            ssh.HostKeyCallback
	logger            *slog.Logger
	reviewer          *approvalReviewer
}

func isSFTPRequest(req *ssh.Request) bool {
	if req.Type != "subsystem" {
		return false
	}
	var payload struct{ Name string }
	return ssh.Unmarshal(req.Payload, &payload) == nil && payload.Name == "sftp"
}

func (s gatewaySession) handle(ctx context.Context, ch ssh.Channel, requests <-chan *ssh.Request, startSFTP func()) {
	defer ch.Close()
	for req := range requests {
		if s.config.SFTP.Enabled && isSFTPRequest(req) {
			if startSFTP != nil {
				startSFTP()
			}
			req.Reply(true, nil)
			go func() {
				for request := range requests {
					request.Reply(false, nil)
				}
			}()
			code := uint32(0)
			if err := s.serveSFTP(ctx, ch); err != nil {
				code = 255
				s.logger.Warn("sftp session failed", "reason", connectionReason(err))
			}
			finish(ch, code)
			return
		}
		if req.Type != "exec" {
			if s.config.metrics != nil {
				s.config.metrics.protocolRejections.WithLabelValues("request").Inc()
			}
			s.logger.Warn("ssh request rejected", "request_type", req.Type, "reason", "unsupported_session_request")
			req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if ssh.Unmarshal(req.Payload, &payload) != nil {
			if s.config.metrics != nil {
				s.config.metrics.protocolRejections.WithLabelValues("malformed_exec").Inc()
			}
			s.logger.Warn("ssh request rejected", "request_type", "exec", "reason", "malformed_exec_request")
			req.Reply(false, nil)
			return
		}
		req.Reply(true, nil)
		go func() {
			for r := range requests {
				r.Reply(false, nil)
			}
		}()
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(payload.Command)))
		logger := s.logger.With("backend_user", s.backendUser, "command_sha256", hash)
		if s.config.LogCommands {
			logger = logger.With("command", payload.Command)
			logger.Info("ssh command received")
		}
		source, safe, decisionErr := localCommandDecision(s.config, payload.Command)
		if source != "" {
			s.reviewer.remember(s.user, s.backendUser, payload.Command, safe, source)
			logger.Info("command policy", "source", source, "safe", safe)
		}
		if decisionErr != nil {
			if s.config.metrics != nil {
				outcome := "static_denied"
				if source == "blacklist" {
					outcome = "blacklist_denied"
				}
				s.config.metrics.commands.WithLabelValues(outcome).Inc()
			}
			fmt.Fprintln(ch.Stderr(), "denied:", decisionErr)
			logger.Info("denied", "reason", source)
			finish(ch, 126)
			return
		}
		var results []Result
		if source == "" {
			var hit bool
			results, safe, hit = s.reviewer.check(ctx, s.user, s.backendUser, payload.Command)
			logger.Info("approval cache", "hit", hit, "safe", safe)
			if isTier1Approval(results, safe) {
				source = "tier1"
			}
			// Model reasons and provider response bodies stay out of logs.
			for _, r := range results {
				if r.Tier1 != nil {
					logger.Info("tier1 decision", "mode", r.Tier1.Mode, "decision", r.Tier1.Decision, "reason", r.Tier1.Reason, "duration_ms", r.Tier1.DurationMS)
				} else {
					logger.Info("review", "reviewer", r.Name, "safe", r.Safe, "error", r.Error)
				}
			}
		}
		if !safe {
			if s.config.metrics != nil {
				s.config.metrics.commands.WithLabelValues("review_denied").Inc()
			}
			if hasDenyVerdict(results) {
				fmt.Fprintln(ch.Stderr(), "denied: a reviewer denied the command")
			} else {
				fmt.Fprintln(ch.Stderr(), "denied: review could not complete")
			}
			finish(ch, 126)
			return
		}
		started := time.Now()
		code, err := execute(ctx, s.config, s.backendUser, payload.Command, ch, ch.Stderr(), s.identity, s.verify)
		if s.config.metrics != nil {
			outcome := "success"
			if err != nil {
				outcome = "backend_error"
			} else if code != 0 {
				outcome = "nonzero_exit"
			}
			s.config.metrics.commands.WithLabelValues(outcome).Inc()
			s.config.metrics.executionDuration.Observe(time.Since(started).Seconds())
		}
		if err != nil {
			fmt.Fprintln(ch.Stderr(), "execution failed: backend unavailable or session interrupted")
			logger.Warn("backend failed", "backend", s.config.Backend, "reason", connectionReason(err), "error", err.Error())
		} else {
			if s.config.LogCommands {
				logger.Info("backend command finished", "exit_status", code)
			}
			if s.config.suggestions != nil && source == "" {
				if err := s.config.suggestions.record(payload.Command); err != nil {
					logger.Warn("saving whitelist suggestion failed", "error", err)
				}
			}
		}
		finish(ch, code)
		return
	}
}
