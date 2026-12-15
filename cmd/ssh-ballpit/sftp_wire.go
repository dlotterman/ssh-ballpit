package main

import (
	"encoding/binary"
	"errors"
	"io"
)

// SFTP v3 packet types. No extensions are advertised or accepted initially.
const (
	sftpInit     byte = 1
	sftpVersion  byte = 2
	sftpOpen     byte = 3
	sftpClose    byte = 4
	sftpRead     byte = 5
	sftpLstat    byte = 7
	sftpFstat    byte = 8
	sftpOpendir  byte = 11
	sftpReaddir  byte = 12
	sftpRealpath byte = 16
	sftpStat     byte = 17
	sftpReadlink byte = 19
	sftpStatus   byte = 101
	sftpHandle   byte = 102
	sftpData     byte = 103
	sftpName     byte = 104
	sftpAttrs    byte = 105
)

const (
	maxSFTPPacket = 256 * 1024
	maxSFTPRead   = 64 * 1024
)

const (
	sftpOK               = 0
	sftpEOF              = 1
	sftpPermissionDenied = 3
	sftpFailure          = 4
	sftpBadMessage       = 5
	sftpUnsupported      = 8
)

const sftpOpenRead = 1 // SSH_FXF_READ

const (
	sftpAttrSize        = 1
	sftpAttrUIDGID      = 2
	sftpAttrPermissions = 4
	sftpAttrTimes       = 8
	sftpAttrExtended    = 0x80000000
)

type sftpPacket struct {
	kind byte
	id   uint32
	data []byte
}

func readSFTPPacket(r io.Reader) (sftpPacket, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return sftpPacket{}, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size < 5 || size > maxSFTPPacket {
		return sftpPacket{}, errors.New("invalid SFTP frame size")
	}
	data := make([]byte, int(size))
	if _, err := io.ReadFull(r, data); err != nil {
		return sftpPacket{}, err
	}
	return sftpPacket{kind: data[0], id: binary.BigEndian.Uint32(data[1:5]), data: data[5:]}, nil
}

func writeSFTPPacket(w io.Writer, p sftpPacket) error {
	data := make([]byte, 9, 9+len(p.data))
	binary.BigEndian.PutUint32(data, uint32(5+len(p.data)))
	data[4] = p.kind
	binary.BigEndian.PutUint32(data[5:], p.id)
	data = append(data, p.data...)
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func sftpString(value string) []byte {
	data := make([]byte, 4, 4+len(value))
	binary.BigEndian.PutUint32(data, uint32(len(value)))
	return append(data, value...)
}

func sftpError(id, code uint32) sftpPacket {
	data := make([]byte, 4)
	binary.BigEndian.PutUint32(data, code)
	data = append(data, sftpString("request failed")...)
	data = append(data, sftpString("")...)
	return sftpPacket{kind: sftpStatus, id: id, data: data}
}

// A cursor bounds every length before slicing, including nested attribute lists.
type sftpCursor struct {
	data []byte
	bad  bool
}

func (c *sftpCursor) take(n int) []byte {
	if n < 0 || n > len(c.data) {
		c.bad = true
		return nil
	}
	data := c.data[:n]
	c.data = c.data[n:]
	return data
}

func (c *sftpCursor) uint32() uint32 {
	data := c.take(4)
	if data == nil {
		return 0
	}
	return binary.BigEndian.Uint32(data)
}

func (c *sftpCursor) uint64() uint64 {
	data := c.take(8)
	if data == nil {
		return 0
	}
	return binary.BigEndian.Uint64(data)
}

func (c *sftpCursor) str() string {
	n := c.uint32()
	if n > uint32(len(c.data)) {
		c.bad = true
		return ""
	}
	return string(c.take(int(n)))
}

func (c *sftpCursor) done() bool { return !c.bad && len(c.data) == 0 }

func (c *sftpCursor) attrs() {
	flags := c.uint32()
	if flags & ^uint32(sftpAttrSize|sftpAttrUIDGID|sftpAttrPermissions|sftpAttrTimes|sftpAttrExtended) != 0 {
		c.bad = true
		return
	}
	if flags&sftpAttrSize != 0 {
		c.take(8)
	}
	if flags&sftpAttrUIDGID != 0 {
		c.take(8)
	}
	if flags&sftpAttrPermissions != 0 {
		c.take(4)
	}
	if flags&sftpAttrTimes != 0 {
		c.take(8)
	}
	if flags&sftpAttrExtended != 0 {
		n := c.uint32()
		if n > uint32(len(c.data)/8) {
			c.bad = true
			return
		}
		for i := uint32(0); i < n; i++ {
			c.str()
			c.str()
		}
	}
}
