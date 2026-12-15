package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"

	"golang.org/x/crypto/ssh"
)

type sftpOpenHandle struct {
	backend   string
	directory bool
}

type sftpRelay struct {
	backend           io.ReadWriter
	config            Config
	user, backendUser string
	logger            *slog.Logger
	handles           map[string]sftpOpenHandle
}

func (s gatewaySession) serveSFTP(ctx context.Context, frontend ssh.Channel) error {
	stop := context.AfterFunc(ctx, func() { frontend.Close() })
	defer stop()
	client, closeBackend, err := connectBackend(ctx, s.config, s.backendUser, s.identity, s.verify)
	if err != nil {
		return err
	}
	backend, requests, err := client.OpenChannel("session", nil)
	if err != nil {
		closeBackend()
		return fmt.Errorf("open SFTP backend session: %w", err)
	}
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		ssh.DiscardRequests(requests)
	}()
	go func() {
		defer workers.Done()
		io.Copy(io.Discard, backend.Stderr())
	}()
	defer func() {
		backend.Close()
		closeBackend()
		workers.Wait()
	}()
	ok, err := backend.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{s.config.SFTP.BackendSubsystem}))
	if err != nil {
		return fmt.Errorf("request backend SFTP subsystem: %w", err)
	}
	if !ok {
		return errors.New("backend SFTP subsystem unavailable")
	}
	relay := sftpRelay{backend: backend, config: s.config, user: s.user, backendUser: s.backendUser, logger: s.logger, handles: make(map[string]sftpOpenHandle)}
	return relay.run(ctx, frontend)
}

// One request is processed at a time. SSH channel flow control supplies bounded
// backpressure while review is pending; no per-packet goroutines or queues grow.
// MaxConnections consequently also bounds simultaneous file reviews globally.
func (r *sftpRelay) run(ctx context.Context, frontend io.ReadWriter) error {
	defer func() {
		if r.config.metrics != nil {
			r.config.metrics.sftpHandles.Sub(float64(len(r.handles)))
		}
	}()
	hello, err := readSFTPPacket(frontend)
	if err != nil {
		return err
	}
	clientVersion := hello.id // INIT carries the version in the request-ID position.
	if hello.kind != sftpInit || clientVersion < 3 || len(hello.data) != 0 {
		return errors.New("unsupported SFTP initialization")
	}
	if err := writeSFTPPacket(r.backend, sftpPacket{kind: sftpInit, id: 3}); err != nil {
		return err
	}
	version, err := readSFTPPacket(r.backend)
	if err != nil {
		return err
	}
	if version.kind != sftpVersion || version.id != 3 {
		return errors.New("backend must support SFTP v3")
	}
	// Backend extensions are deliberately not advertised. Unknown or mutation
	// extensions receive OP_UNSUPPORTED rather than reaching the backend.
	if err := writeSFTPPacket(frontend, sftpPacket{kind: sftpVersion, id: 3}); err != nil {
		return err
	}
	for {
		request, err := readSFTPPacket(frontend)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		response, err := r.request(ctx, request)
		if err != nil {
			return err
		}
		if err := writeSFTPPacket(frontend, response); err != nil {
			return err
		}
	}
}

func (r *sftpRelay) recordOpen(id uint32, name, outcome string) {
	if r.config.metrics != nil {
		counter := r.config.metrics.sftpOpens
		if outcome == "backend_permission_denied" || outcome == "backend_error" {
			counter = r.config.metrics.sftpBackendOpenFailures
		}
		counter.WithLabelValues(outcome).Inc()
	}
	if r.logger != nil {
		logger := r.logger.With("request_id", id, "path_sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(name))), "outcome", outcome)
		if r.config.SFTP.LogFilePaths {
			logger = logger.With("file_path", name)
		}
		logger.Info("sftp file open")
	}
}

// request returns a status packet for a refused operation. An error ends the session.
func (r *sftpRelay) request(ctx context.Context, packet sftpPacket) (sftpPacket, error) {
	switch packet.kind {
	case sftpOpen:
		return r.handleOpen(ctx, packet)
	case sftpOpendir, sftpStat, sftpLstat, sftpRealpath, sftpReadlink:
		return r.handlePathRequest(ctx, packet)
	case sftpRead, sftpClose, sftpFstat, sftpReaddir:
		return r.handleHandleRequest(ctx, packet)
	default:
		return sftpError(packet.id, sftpUnsupported), nil
	}
}

func (r *sftpRelay) handleOpen(ctx context.Context, packet sftpPacket) (sftpPacket, error) {
	cursor := sftpCursor{data: packet.data}
	name := cursor.str()
	flags := cursor.uint32()
	cursor.attrs()
	if !cursor.done() {
		return sftpError(packet.id, sftpBadMessage), nil
	}
	// READ must be the only flag; even unknown bits and EXCL are rejected.
	if flags != sftpOpenRead {
		r.recordOpen(packet.id, name, "flags_rejected")
		return sftpError(packet.id, sftpPermissionDenied), nil
	}
	if len(r.handles) >= r.config.SFTP.MaxHandles {
		r.recordOpen(packet.id, name, "handle_limit")
		return sftpError(packet.id, sftpFailure), nil
	}
	outcome, safe := reviewFile(ctx, r.config, r.user, r.backendUser, name)
	r.recordOpen(packet.id, name, outcome)
	if !safe {
		return sftpError(packet.id, sftpPermissionDenied), nil
	}
	response, err := r.forward(ctx, packet, 0)
	if err == nil && response.kind == sftpStatus {
		cursor := sftpCursor{data: response.data}
		if cursor.uint32() == sftpPermissionDenied {
			r.recordOpen(packet.id, name, "backend_permission_denied")
		} else {
			r.recordOpen(packet.id, name, "backend_error")
		}
	}
	return response, err
}

func (r *sftpRelay) handlePathRequest(ctx context.Context, packet sftpPacket) (sftpPacket, error) {
	cursor := sftpCursor{data: packet.data}
	name := cursor.str()
	if !cursor.done() || !validSFTPPath(name) {
		return sftpError(packet.id, sftpBadMessage), nil
	}
	if packet.kind == sftpOpendir && len(r.handles) >= r.config.SFTP.MaxHandles {
		return sftpError(packet.id, sftpFailure), nil
	}
	return r.forward(ctx, packet, 0)
}

func (r *sftpRelay) handleHandleRequest(ctx context.Context, packet sftpPacket) (sftpPacket, error) {
	cursor := sftpCursor{data: packet.data}
	frontendHandle := cursor.str()
	var offset uint64
	var readSize uint32
	if packet.kind == sftpRead {
		offset = cursor.uint64()
		readSize = cursor.uint32()
	}
	if !cursor.done() {
		return sftpError(packet.id, sftpBadMessage), nil
	}
	handle, ok := r.handles[frontendHandle]
	if !ok || (packet.kind == sftpRead && handle.directory) || (packet.kind == sftpReaddir && !handle.directory) {
		return sftpError(packet.id, sftpPermissionDenied), nil
	}
	if packet.kind == sftpRead && readSize > maxSFTPRead {
		// Older rclone clients advance pipelined offsets by the requested
		// length. A short DATA reply mid-file would leave a gap.
		if readSize > maxSFTPPacket-9 {
			return sftpError(packet.id, sftpFailure), nil
		}
		return r.readChunks(ctx, packet.id, handle.backend, offset, readSize)
	}
	packet.data = sftpString(handle.backend)
	if packet.kind == sftpRead {
		packet.data = binary.BigEndian.AppendUint64(packet.data, offset)
		packet.data = binary.BigEndian.AppendUint32(packet.data, readSize)
	}
	response, err := r.forward(ctx, packet, readSize)
	if err != nil {
		return sftpPacket{}, err
	}
	if packet.kind == sftpClose {
		cursor := sftpCursor{data: response.data}
		if cursor.uint32() != sftpOK {
			return sftpPacket{}, errors.New("backend SFTP close failed")
		}
		delete(r.handles, frontendHandle)
		if r.config.metrics != nil {
			r.config.metrics.sftpHandles.Dec()
		}
	}
	return response, nil
}

func (r *sftpRelay) forward(ctx context.Context, packet sftpPacket, readSize uint32) (sftpPacket, error) {
	// A deadline can expire during a model review. Never open afterward.
	if err := ctx.Err(); err != nil {
		return sftpPacket{}, err
	}
	if err := writeSFTPPacket(r.backend, packet); err != nil {
		return sftpPacket{}, err
	}
	response, err := readSFTPPacket(r.backend)
	if err != nil {
		return sftpPacket{}, err
	}
	if response.id != packet.id || !validSFTPResponse(packet.kind, response, readSize) {
		return sftpPacket{}, errors.New("invalid backend SFTP response")
	}
	if response.kind == sftpHandle {
		return r.trackHandle(packet, response)
	}
	if response.kind == sftpData && r.config.metrics != nil {
		cursor := sftpCursor{data: response.data}
		r.config.metrics.sftpBytes.Add(float64(len(cursor.str())))
	}
	return response, nil
}

func (r *sftpRelay) trackHandle(packet, response sftpPacket) (sftpPacket, error) {
	cursor := sftpCursor{data: response.data}
	backendHandle := cursor.str()
	// A backend cannot alias a newly approved open to an existing handle.
	for _, handle := range r.handles {
		if handle.backend == backendHandle {
			return sftpPacket{}, errors.New("duplicate backend SFTP handle")
		}
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return sftpPacket{}, err
	}
	key := hex.EncodeToString(token[:])
	r.handles[key] = sftpOpenHandle{backend: backendHandle, directory: packet.kind == sftpOpendir}
	if r.config.metrics != nil {
		r.config.metrics.sftpHandles.Inc()
	}
	response.data = sftpString(key)
	return response, nil
}

func validSFTPResponse(request byte, packet sftpPacket, readSize uint32) bool {
	cursor := sftpCursor{data: packet.data}
	switch packet.kind {
	case sftpStatus:
		code := cursor.uint32()
		cursor.str()
		cursor.str()
		if code == sftpOK && request != sftpClose {
			return false
		}
	case sftpHandle:
		if request != sftpOpen && request != sftpOpendir {
			return false
		}
		handle := cursor.str()
		if len(handle) == 0 || len(handle) > 256 {
			return false
		}
	case sftpData:
		if request != sftpRead {
			return false
		}
		if uint32(len(cursor.str())) > readSize {
			return false
		}
	case sftpAttrs:
		if request != sftpStat && request != sftpLstat && request != sftpFstat {
			return false
		}
		cursor.attrs()
	case sftpName:
		if request != sftpReaddir && request != sftpRealpath && request != sftpReadlink {
			return false
		}
		count := cursor.uint32()
		if ((request == sftpRealpath || request == sftpReadlink) && count != 1) || count > uint32(len(cursor.data)/12) {
			return false
		}
		for i := uint32(0); i < count; i++ {
			cursor.str()
			cursor.str()
			cursor.attrs()
		}
	default:
		return false
	}
	return cursor.done()
}

// readChunks assembles one frontend DATA frame. Synchronous exchanges allow
// the backend request ID to be reused after each completed read.
func (r *sftpRelay) readChunks(ctx context.Context, id uint32, handle string, offset uint64, size uint32) (sftpPacket, error) {
	data := make([]byte, 4, 4+int(size))
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return sftpPacket{}, err
		}
		length := min(remaining, uint32(maxSFTPRead))
		args := binary.BigEndian.AppendUint64(sftpString(handle), offset)
		args = binary.BigEndian.AppendUint32(args, length)
		if err := writeSFTPPacket(r.backend, sftpPacket{kind: sftpRead, id: id, data: args}); err != nil {
			return sftpPacket{}, err
		}
		reply, err := readSFTPPacket(r.backend)
		if err != nil {
			return sftpPacket{}, err
		}
		if reply.id != id || !validSFTPResponse(sftpRead, reply, length) {
			return sftpPacket{}, errors.New("invalid backend read response")
		}
		if reply.kind == sftpStatus {
			if binary.BigEndian.Uint32(reply.data) == sftpEOF && len(data) > 4 {
				break
			}
			return reply, nil
		}
		// validSFTPResponse checked the four-byte string length against the payload.
		chunk := reply.data[4:]
		if len(chunk) == 0 || uint64(len(chunk)) > math.MaxUint64-offset {
			return sftpError(id, sftpFailure), nil
		}
		data = append(data, chunk...)
		remaining -= uint32(len(chunk))
		offset += uint64(len(chunk))
	}
	binary.BigEndian.PutUint32(data, uint32(len(data)-4))
	if r.config.metrics != nil {
		r.config.metrics.sftpBytes.Add(float64(len(data) - 4))
	}
	return sftpPacket{kind: sftpData, id: id, data: data}, nil
}
