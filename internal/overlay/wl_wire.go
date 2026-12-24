package overlay

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// waylandSocketPath resolves the Wayland compositor Unix socket path according
// to the Wayland client convention ($XDG_RUNTIME_DIR/$WAYLAND_DISPLAY).
func waylandSocketPath() (string, error) {
	disp := os.Getenv("WAYLAND_DISPLAY")
	if disp == "" {
		disp = "wayland-0"
	}
	if filepath.IsAbs(disp) {
		return disp, nil
	}
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		return "", fmt.Errorf("XDG_RUNTIME_DIR is not set")
	}
	return filepath.Join(rt, disp), nil
}

// wlEncoder builds a single Wayland wire message payload (arguments only;
// buildMsg prepends the 8-byte header).
type wlEncoder struct {
	b []byte
}

func (e *wlEncoder) putUint32(v uint32) {
	e.b = binary.NativeEndian.AppendUint32(e.b, v)
}

func (e *wlEncoder) putInt32(v int32) {
	e.b = binary.NativeEndian.AppendUint32(e.b, uint32(v))
}

func (e *wlEncoder) putString(s string) {
	n := uint32(len(s) + 1) // includes trailing NUL
	e.putUint32(n)
	e.b = append(e.b, s...)
	e.b = append(e.b, 0)
	if rem := int(n % 4); rem != 0 {
		for i := 0; i < 4-rem; i++ {
			e.b = append(e.b, 0)
		}
	}
}

// buildMsg frames objID, op, and payload into a complete Wayland wire message.
func buildMsg(objID uint32, op uint16, payload []byte) ([]byte, error) {
	size := 8 + len(payload)
	if size > 0xFFFF || size%4 != 0 {
		return nil, fmt.Errorf("wayland wire: invalid message size %d", size)
	}
	msg := make([]byte, size)
	binary.NativeEndian.PutUint32(msg[0:4], objID)
	binary.NativeEndian.PutUint32(msg[4:8], (uint32(size)<<16)|uint32(op))
	copy(msg[8:], payload)
	return msg, nil
}

// wlDecoder reads arguments from a Wayland wire message payload.
type wlDecoder struct {
	b []byte
}

func (d *wlDecoder) uint32() (uint32, bool) {
	if len(d.b) < 4 {
		return 0, false
	}
	v := binary.NativeEndian.Uint32(d.b[:4])
	d.b = d.b[4:]
	return v, true
}

func (d *wlDecoder) int32() (int32, bool) {
	v, ok := d.uint32()
	return int32(v), ok
}

func (d *wlDecoder) string() (string, bool) {
	n, ok := d.uint32()
	if !ok {
		return "", false
	}
	if n == 0 {
		return "", true
	}
	if n > uint32(len(d.b)) {
		return "", false
	}
	padded := (int(n) + 3) &^ 3
	if padded > len(d.b) {
		return "", false
	}
	raw := d.b[:n]
	if raw[len(raw)-1] == 0 {
		raw = raw[:len(raw)-1]
	}
	s := string(raw)
	d.b = d.b[padded:]
	return s, true
}

// writeMsg writes a framed Wayland message (and optional SCM_RIGHTS file
// descriptors) to the compositor Unix socket, handling short writes.
func writeMsg(conn *net.UnixConn, data []byte, fds ...int) error {
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	for len(data) > 0 {
		n, _, err := conn.WriteMsgUnix(data, oob, nil)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("wayland wire: short write (0 bytes)")
		}
		data = data[n:]
		oob = nil // send ancillary FDs at most once
	}
	return nil
}

// closeOOBFDs closes any file descriptors received in ancillary socket control
// data so the reader never leaks FDs from unhandled compositor events.
func closeOOBFDs(oob []byte) {
	if len(oob) == 0 {
		return
	}
	scms, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return
	}
	for _, scm := range scms {
		fds, err := unix.ParseUnixRights(&scm)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}
}

// createShmFile allocates an anonymous shared-memory file of size bytes via
// memfd_create and maps it read/write for wl_shm pixel buffers.
func createShmFile(size int) (int, []byte, error) {
	fd, err := unix.MemfdCreate("vole-overlay", unix.MFD_CLOEXEC)
	if err != nil {
		return -1, nil, fmt.Errorf("memfd_create: %w", err)
	}
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		_ = unix.Close(fd)
		return -1, nil, fmt.Errorf("ftruncate(%d): %w", size, err)
	}
	mem, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = unix.Close(fd)
		return -1, nil, fmt.Errorf("mmap(%d): %w", size, err)
	}
	return fd, mem, nil
}
