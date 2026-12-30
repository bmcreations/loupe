package usbmux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
)

// Container is one app's data container. Reads must run one at a time.
// Close can interrupt a read.
type Container struct {
	c      net.Conn
	packet uint64
}

// OpenContainer asks House Arrest for the whole container. On success the
// same socket switches from lockdown plists to Apple File Conduit packets.
func OpenContainer(ctx context.Context, udid, bundle string) (*Container, error) {
	c, err := StartService(ctx, udid, "com.apple.mobile.house_arrest")
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	err = lockdownSend(c, map[string]any{"Command": "VendContainer", "Identifier": bundle})
	if err == nil {
		var m map[string]any
		m, err = lockdownRecv(c)
		if err == nil && m["Status"] != "Complete" {
			err = errors.New("house arrest refused the container")
		}
	}
	stop()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return &Container{c: c}, nil
}

func (a *Container) Close() { a.c.Close() }

const (
	afcStatus   = 1
	afcData     = 2
	afcFileInfo = 10
	afcOpen     = 13
	afcHandle   = 14
	afcRead     = 15
	afcClose    = 20
	afcHeader   = 40
)

// call accepts only the reply shape for this request. Data follows the
// header. Handles and status codes are part of the header itself.
func (a *Container) call(op uint64, args []byte, want uint64, limit int) ([]byte, error) {
	le := binary.LittleEndian
	h := make([]byte, afcHeader, afcHeader+len(args))
	copy(h, "CFA6LPAA")
	le.PutUint64(h[8:], uint64(afcHeader+len(args)))
	le.PutUint64(h[16:], uint64(afcHeader+len(args)))
	le.PutUint64(h[24:], a.packet)
	le.PutUint64(h[32:], op)
	if _, err := a.c.Write(append(h, args...)); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(a.c, h); err != nil {
		return nil, err
	}
	full, header := le.Uint64(h[8:]), le.Uint64(h[16:])
	if string(h[:8]) != "CFA6LPAA" || le.Uint64(h[24:]) != a.packet || le.Uint64(h[32:]) != want {
		return nil, fmt.Errorf("afc: unexpected reply to %d", op)
	}
	a.packet++
	if want == afcData {
		if header != afcHeader || full < header || full-header > uint64(limit) {
			return nil, errors.New("afc: invalid data length")
		}
	} else if header != afcHeader+8 || full != header {
		return nil, errors.New("afc: invalid result length")
	}
	b := make([]byte, full-afcHeader)
	if _, err := io.ReadFull(a.c, b); err != nil {
		return nil, err
	}
	if want == afcStatus && le.Uint64(b) != 0 {
		return nil, errors.New("afc: close failed")
	}
	return b, nil
}

// ReadFile reads a regular file up to limit bytes. Any error retires the
// socket, even a missing path: a reinstall may have moved the container.
func (a *Container) ReadFile(ctx context.Context, path string, limit int) ([]byte, error) {
	stop := context.AfterFunc(ctx, a.Close)
	b, err := a.read(path, limit)
	stop()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		a.Close()
		return nil, err
	}
	return b, nil
}

func (a *Container) read(path string, limit int) ([]byte, error) {
	name := append([]byte(path), 0)
	info, err := a.call(afcFileInfo, name, afcData, 64<<10)
	if err != nil {
		return nil, err
	}
	var kind, size string
	for len(info) > 0 {
		key, rest, ok := bytes.Cut(info, []byte{0})
		val, tail, terminated := bytes.Cut(rest, []byte{0})
		if !ok || !terminated {
			return nil, errors.New("afc: malformed file info")
		}
		switch string(key) {
		case "st_ifmt":
			kind = string(val)
		case "st_size":
			size = string(val)
		}
		info = tail
	}
	n, err := strconv.Atoi(size)
	if kind != "S_IFREG" || err != nil || n < 0 || n > limit {
		return nil, errors.New("afc: not a small regular file")
	}
	le := binary.LittleEndian
	fd, err := a.call(afcOpen, append(le.AppendUint64(nil, 1), name...), afcHandle, 0) // AFC_FOPEN_RDONLY
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, n)
	for {
		// A writer may have appended since stat. Ask for one extra byte at
		// the limit so a growing file never looks like a successful short read.
		count := min(1<<20, limit-len(out)+1)
		chunk, err := a.call(afcRead, le.AppendUint64(fd, uint64(count)), afcData, count)
		if err != nil {
			return nil, err
		}
		if len(chunk) == 0 {
			break
		}
		if len(chunk) > limit-len(out) {
			return nil, errors.New("afc: file grew past limit")
		}
		out = append(out, chunk...)
	}
	if len(out) < n {
		return nil, io.ErrUnexpectedEOF
	}
	_, err = a.call(afcClose, fd, afcStatus, 0)
	return out, err
}
