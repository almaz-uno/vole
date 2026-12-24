package overlay

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Wayland core & wlr-layer-shell-unstable-v1 protocol constants.
const (
	wlDisplayID uint32 = 1

	// wl_display
	opDisplaySync        uint16 = 0
	opDisplayGetRegistry uint16 = 1
	evDisplayError       uint16 = 0
	evDisplayDeleteID    uint16 = 1

	// wl_registry
	opRegistryBind         uint16 = 0
	evRegistryGlobal       uint16 = 0
	evRegistryGlobalRemove uint16 = 1

	// wl_callback
	evCallbackDone uint16 = 0

	// wl_compositor
	opCompositorCreateSurface uint16 = 0
	opCompositorCreateRegion  uint16 = 1

	// wl_region
	opRegionDestroy uint16 = 0

	// wl_shm / wl_shm_pool / wl_buffer
	opShmCreatePool       uint16 = 0
	opShmPoolCreateBuffer uint16 = 0
	opShmPoolDestroy      uint16 = 1
	opBufferDestroy       uint16 = 0
	evBufferRelease       uint16 = 0
	wlShmFormatARGB8888   uint32 = 0 // premultiplied BGRA in memory on little-endian

	// wl_surface
	opSurfaceDestroy        uint16 = 0
	opSurfaceAttach         uint16 = 1
	opSurfaceDamage         uint16 = 2
	opSurfaceSetInputRegion uint16 = 5
	opSurfaceCommit         uint16 = 6
	evSurfaceEnter          uint16 = 0
	evSurfaceLeave          uint16 = 1

	// wl_output
	opOutputRelease  uint16 = 0
	evOutputGeometry uint16 = 0
	evOutputMode     uint16 = 1
	evOutputScale    uint16 = 3
	wlOutputCurrent  uint32 = 1 // WL_OUTPUT_MODE_CURRENT

	// zwlr_layer_shell_v1
	opLayerShellGetLayerSurface uint16 = 0
	opLayerShellDestroy         uint16 = 1
	wlrLayerOverlay             uint32 = 3

	// zwlr_layer_surface_v1
	opLayerSurfaceSetSize                uint16 = 0
	opLayerSurfaceSetAnchor              uint16 = 1
	opLayerSurfaceSetExclusiveZone       uint16 = 2
	opLayerSurfaceSetMargin              uint16 = 3
	opLayerSurfaceSetKeyboardInteractive uint16 = 4
	opLayerSurfaceAckConfigure           uint16 = 6
	opLayerSurfaceDestroy                uint16 = 7
	evLayerSurfaceConfigure              uint16 = 0
	evLayerSurfaceClosed                 uint16 = 1
	wlrAnchorTop                         uint32 = 1

	wlRoundtripTimeout = 3 * time.Second
	wlConfigureTimeout = 500 * time.Millisecond
)

type wlGlobal struct {
	name    uint32
	version uint32
}

type wlOutputInfo struct {
	globalName uint32
	id         uint32
	version    uint32
	physW      int
	physH      int
	transform  int32 // odd values (90/270/flipped-90/flipped-270) swap width and height
	scale      int
}

func (o *wlOutputInfo) logicalWidth() int {
	w := o.physW
	if (o.transform & 1) != 0 {
		w = o.physH
	}
	if w <= 0 {
		return 0
	}
	return w / maxInt(o.scale, 1)
}

type wlConfigure struct {
	serial uint32
	w, h   uint32
}

type shmSlot struct {
	id   uint32
	data []byte
	busy bool
}

// waylandSurface renders the overlay via wl_shm onto a zwlr_layer_shell_v1
// top-centered, click-through, non-focusable overlay surface.
//
// Write methods (Show, Present, Hide, Close) are called exclusively from
// Overlay's loop goroutine; a dedicated reader goroutine processes incoming
// compositor events and updates shared state protected by mu.
type waylandSurface struct {
	conn *net.UnixConn

	// Bound singleton globals (immutable after newWaylandSurface).
	registryID    uint32
	compositorID  uint32
	shmID         uint32
	layerShellID  uint32
	layerShellVer uint32

	// Active surface & SHM double-buffer state (owned by loop goroutine, with
	// buffer busy flags and surfaceClosed/unackedConfigure synchronized via mu).
	wlSurfID    uint32
	layerSurfID uint32
	shmPoolID   uint32
	shmFD       int
	shmMem      []byte
	slots       [2]*shmSlot
	bufW, bufH  int
	configuredW int
	configuredH int

	mu               sync.Mutex
	nextID           uint32
	freeIDs          []uint32
	globals          map[string]wlGlobal
	pendingOutputs   []wlGlobal
	retiredOutputs   []*wlOutputInfo
	outputs          map[uint32]*wlOutputInfo // keyed by wl_output object ID
	activeOutputs    map[uint32]struct{}
	syncWaiters      map[uint32]chan struct{}
	buffers          map[uint32]*shmSlot
	retiredBufs      map[uint32]struct{} // busy buffers awaiting wl_buffer.release before destroy
	readyDestroyBufs []uint32            // retired buffers released by compositor, ready for destroy
	activeLayerSurf  uint32
	activeWlSurf     uint32
	cfgWaiter        chan wlConfigure
	unackedConfigure *wlConfigure
	surfaceClosed    bool
	fatalErr         error

	deadCh     chan struct{}
	deadOnce   sync.Once
	readerDone chan struct{}
}

var _ surface = (*waylandSurface)(nil)

// NewWayland connects to the Wayland compositor and creates an overlay backed
// by zwlr_layer_shell_v1 (supported by KWin / KDE Plasma and wlroots
// compositors). Returns an error if the compositor does not advertise
// wl_compositor, wl_shm, or zwlr_layer_shell_v1.
func NewWayland(opts Options) (*Overlay, error) {
	surf, err := newWaylandSurface()
	if err != nil {
		return nil, err
	}
	return newOverlay(surf, opts), nil
}

func newWaylandSurface() (*waylandSurface, error) {
	sockPath, err := waylandSocketPath()
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("wayland overlay: connect %s: %w", sockPath, err)
	}

	s := &waylandSurface{
		conn:          conn,
		shmFD:         -1,
		nextID:        2,
		globals:       make(map[string]wlGlobal),
		outputs:       make(map[uint32]*wlOutputInfo),
		activeOutputs: make(map[uint32]struct{}),
		syncWaiters:   make(map[uint32]chan struct{}),
		buffers:       make(map[uint32]*shmSlot),
		retiredBufs:   make(map[uint32]struct{}),
		deadCh:        make(chan struct{}),
		readerDone:    make(chan struct{}),
	}
	// Allocate registryID before starting reader so registryID is immutable
	// once concurrent reads begin.
	s.registryID = s.allocID()
	go s.reader()

	// 1. Discover globals via wl_display.get_registry + roundtrip.
	var enc wlEncoder
	enc.putUint32(s.registryID)
	if err := s.send(wlDisplayID, opDisplayGetRegistry, enc.b); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: get_registry: %w", err)
	}
	if err := s.roundtrip(wlRoundtripTimeout); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: initial roundtrip: %w", err)
	}

	s.mu.Lock()
	comp, okComp := s.globals["wl_compositor"]
	shm, okShm := s.globals["wl_shm"]
	shell, okShell := s.globals["zwlr_layer_shell_v1"]
	s.mu.Unlock()

	if !okComp || !okShm {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: missing core globals (compositor=%v shm=%v)", okComp, okShm)
	}
	if !okShell {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: compositor does not support zwlr_layer_shell_v1")
	}

	// 2. Bind required singletons and advertised outputs.
	compVer := minUint32(comp.version, 4)
	s.compositorID = s.allocID()
	if err := s.bindGlobal(comp.name, "wl_compositor", compVer, s.compositorID); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: bind wl_compositor: %w", err)
	}

	s.shmID = s.allocID()
	if err := s.bindGlobal(shm.name, "wl_shm", 1, s.shmID); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: bind wl_shm: %w", err)
	}

	s.layerShellVer = minUint32(shell.version, 4)
	s.layerShellID = s.allocID()
	if err := s.bindGlobal(shell.name, "zwlr_layer_shell_v1", s.layerShellVer, s.layerShellID); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: bind zwlr_layer_shell_v1: %w", err)
	}

	if err := s.syncOutputs(); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: bind wl_output: %w", err)
	}

	// 3. Second roundtrip so initial wl_output geometry/mode/scale events arrive.
	if err := s.roundtrip(wlRoundtripTimeout); err != nil {
		s.Close()
		return nil, fmt.Errorf("wayland overlay: post-bind roundtrip: %w", err)
	}
	return s, nil
}

// syncOutputs binds newly hotplugged wl_output globals and releases unplugged
// outputs (writer goroutine only).
func (s *waylandSurface) syncOutputs() error {
	s.mu.Lock()
	pending := s.pendingOutputs
	s.pendingOutputs = nil
	retired := s.retiredOutputs
	s.retiredOutputs = nil
	s.mu.Unlock()

	for _, o := range retired {
		if o.version >= 3 {
			_ = s.send(o.id, opOutputRelease, nil)
		}
	}
	for _, out := range pending {
		ver := minUint32(out.version, 3)
		id := s.allocID()
		s.mu.Lock()
		s.outputs[id] = &wlOutputInfo{globalName: out.name, id: id, version: ver, scale: 1}
		s.mu.Unlock()
		if err := s.bindGlobal(out.name, "wl_output", ver, id); err != nil {
			return err
		}
	}
	return nil
}

// drainRetiredBuffers destroys any retired wl_buffers that the compositor has
// already released (writer goroutine only).
func (s *waylandSurface) drainRetiredBuffers() {
	s.mu.Lock()
	ids := s.readyDestroyBufs
	s.readyDestroyBufs = nil
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.send(id, opBufferDestroy, nil)
	}
}

func (s *waylandSurface) allocID() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.freeIDs); n > 0 {
		id := s.freeIDs[n-1]
		s.freeIDs = s.freeIDs[:n-1]
		return id
	}
	id := s.nextID
	s.nextID++
	return id
}

func (s *waylandSurface) send(objID uint32, op uint16, payload []byte, fds ...int) error {
	s.mu.Lock()
	ferr := s.fatalErr
	s.mu.Unlock()
	if ferr != nil {
		return ferr
	}
	msg, err := buildMsg(objID, op, payload)
	if err != nil {
		return err
	}
	return writeMsg(s.conn, msg, fds...)
}

func (s *waylandSurface) bindGlobal(name uint32, iface string, version, newID uint32) error {
	var enc wlEncoder
	enc.putUint32(name)
	enc.putString(iface)
	enc.putUint32(version)
	enc.putUint32(newID)
	return s.send(s.registryID, opRegistryBind, enc.b)
}

func (s *waylandSurface) roundtrip(timeout time.Duration) error {
	cbID := s.allocID()
	ch := make(chan struct{})
	s.mu.Lock()
	s.syncWaiters[cbID] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.syncWaiters, cbID)
		s.mu.Unlock()
	}()

	var enc wlEncoder
	enc.putUint32(cbID)
	if err := s.send(wlDisplayID, opDisplaySync, enc.b); err != nil {
		return err
	}

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ch:
		return nil
	case <-s.deadCh:
		s.mu.Lock()
		err := s.fatalErr
		s.mu.Unlock()
		if err == nil {
			err = fmt.Errorf("wayland connection closed")
		}
		return err
	case <-t.C:
		return fmt.Errorf("timed out waiting for compositor sync")
	}
}

func (s *waylandSurface) Show(w, h int) (int, error) {
	// Always start from a clean surface so KWin places it on the currently
	// active monitor and performs a fresh layer-surface configure handshake.
	s.teardownSurface()
	s.drainRetiredBuffers()
	_ = s.syncOutputs()

	s.mu.Lock()
	ferr := s.fatalErr
	s.mu.Unlock()
	if ferr != nil {
		return 0, ferr
	}

	wlSurf := s.allocID()
	var enc wlEncoder
	enc.putUint32(wlSurf)
	if err := s.send(s.compositorID, opCompositorCreateSurface, enc.b); err != nil {
		return 0, err
	}

	// Empty input region makes the overlay click-through (pointer events pass
	// through to windows below).
	regionID := s.allocID()
	enc.b = nil
	enc.putUint32(regionID)
	if err := s.send(s.compositorID, opCompositorCreateRegion, enc.b); err != nil {
		_ = s.send(wlSurf, opSurfaceDestroy, nil)
		return 0, err
	}
	enc.b = nil
	enc.putUint32(regionID)
	_ = s.send(wlSurf, opSurfaceSetInputRegion, enc.b)
	_ = s.send(regionID, opRegionDestroy, nil)

	layerSurf := s.allocID()
	enc.b = nil
	enc.putUint32(layerSurf)
	enc.putUint32(wlSurf)
	enc.putUint32(0) // output = NULL: compositor picks the active monitor
	enc.putUint32(wlrLayerOverlay)
	enc.putString("vole")
	if err := s.send(s.layerShellID, opLayerShellGetLayerSurface, enc.b); err != nil {
		_ = s.send(wlSurf, opSurfaceDestroy, nil)
		return 0, err
	}

	s.wlSurfID = wlSurf
	s.layerSurfID = layerSurf
	s.configuredW, s.configuredH = 0, 0
	s.mu.Lock()
	s.activeWlSurf = wlSurf
	s.activeLayerSurf = layerSurf
	s.surfaceClosed = false
	s.unackedConfigure = nil
	clear(s.activeOutputs)
	s.mu.Unlock()

	// Configure top-centered, non-exclusive, non-focusable layer surface.
	s.sendLayerConfig(layerSurf, w, h)

	if err := s.commitAndWaitConfigure(wlSurf, layerSurf, w, h); err != nil {
		s.teardownSurface()
		return 0, err
	}
	if err := s.allocBuffers(w, h); err != nil {
		s.teardownSurface()
		return 0, err
	}
	return s.MonitorWidth(), nil
}

func (s *waylandSurface) sendLayerConfig(layerSurf uint32, w, h int) {
	var enc wlEncoder
	enc.putUint32(uint32(w))
	enc.putUint32(uint32(h))
	_ = s.send(layerSurf, opLayerSurfaceSetSize, enc.b)

	enc.b = nil
	enc.putUint32(wlrAnchorTop) // top only → horizontally centered
	_ = s.send(layerSurf, opLayerSurfaceSetAnchor, enc.b)

	enc.b = nil
	enc.putInt32(-1) // do not reserve space or shift maximized windows
	_ = s.send(layerSurf, opLayerSurfaceSetExclusiveZone, enc.b)

	enc.b = nil
	enc.putInt32(topMargin) // top
	enc.putInt32(0)         // right
	enc.putInt32(0)         // bottom
	enc.putInt32(0)         // left
	_ = s.send(layerSurf, opLayerSurfaceSetMargin, enc.b)

	enc.b = nil
	enc.putUint32(0) // keyboard interactivity: none
	_ = s.send(layerSurf, opLayerSurfaceSetKeyboardInteractive, enc.b)
}

// commitAndWaitConfigure commits wlSurf and waits until a matching configure
// event for (wantW, wantH) arrives (or a zero-sized configure), acknowledging
// every received configure serial and skipping stale in-flight configures.
func (s *waylandSurface) commitAndWaitConfigure(wlSurf, layerSurf uint32, wantW, wantH int) error {
	ch := make(chan wlConfigure, 4)
	s.mu.Lock()
	if s.fatalErr != nil {
		err := s.fatalErr
		s.mu.Unlock()
		return err
	}
	if s.surfaceClosed {
		s.mu.Unlock()
		return fmt.Errorf("wayland overlay: layer_surface closed")
	}
	s.cfgWaiter = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.cfgWaiter == ch {
			s.cfgWaiter = nil
		}
		s.mu.Unlock()
	}()

	if err := s.send(wlSurf, opSurfaceCommit, nil); err != nil {
		return err
	}

	t := time.NewTimer(wlConfigureTimeout)
	defer t.Stop()
	for {
		select {
		case cfg, ok := <-ch:
			if !ok {
				return fmt.Errorf("wayland overlay: layer_surface closed during configure")
			}
			var enc wlEncoder
			enc.putUint32(cfg.serial)
			if err := s.send(layerSurf, opLayerSurfaceAckConfigure, enc.b); err != nil {
				return err
			}
			if cfg.w > 0 && cfg.h > 0 {
				s.configuredW, s.configuredH = int(cfg.w), int(cfg.h)
			} else {
				s.configuredW, s.configuredH = wantW, wantH
			}
			// Accept matching size or compositor-delegated size (0).
			if (cfg.w == 0 || int(cfg.w) == wantW) && (cfg.h == 0 || int(cfg.h) == wantH) {
				return nil
			}
		case <-s.deadCh:
			return fmt.Errorf("wayland overlay: compositor disconnected during configure")
		case <-t.C:
			return fmt.Errorf("wayland overlay: timed out waiting for layer_surface configure")
		}
	}
}

func (s *waylandSurface) MonitorWidth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for outID := range s.activeOutputs {
		if o := s.outputs[outID]; o != nil {
			if lw := o.logicalWidth(); lw > 0 {
				return lw
			}
		}
	}
	// Fall back to the narrowest known output before wl_surface.enter arrives.
	best := 0
	for _, o := range s.outputs {
		lw := o.logicalWidth()
		if lw <= 0 {
			continue
		}
		if best == 0 || lw < best {
			best = lw
		}
	}
	return best
}

func (s *waylandSurface) Present(bgra []byte, w, h int, resized bool) error {
	s.drainRetiredBuffers()
	if s.wlSurfID == 0 || s.layerSurfID == 0 {
		return nil
	}
	s.mu.Lock()
	closed := s.surfaceClosed
	ferr := s.fatalErr
	unacked := s.unackedConfigure
	s.unackedConfigure = nil
	s.mu.Unlock()

	if ferr != nil {
		return ferr
	}
	if closed {
		s.teardownSurface()
		return nil
	}
	if unacked != nil {
		var enc wlEncoder
		enc.putUint32(unacked.serial)
		_ = s.send(s.layerSurfID, opLayerSurfaceAckConfigure, enc.b)
		if unacked.w > 0 && unacked.h > 0 {
			s.configuredW, s.configuredH = int(unacked.w), int(unacked.h)
		}
	}

	if s.configuredW != w || s.configuredH != h {
		var enc wlEncoder
		enc.putUint32(uint32(w))
		enc.putUint32(uint32(h))
		if err := s.send(s.layerSurfID, opLayerSurfaceSetSize, enc.b); err != nil {
			return err
		}
		if err := s.commitAndWaitConfigure(s.wlSurfID, s.layerSurfID, w, h); err != nil {
			s.mu.Lock()
			wasClosed := s.surfaceClosed
			s.mu.Unlock()
			if wasClosed {
				s.teardownSurface()
				return nil
			}
			return err
		}
	}
	if resized || w != s.bufW || h != s.bufH {
		if err := s.allocBuffers(w, h); err != nil {
			return err
		}
	}

	// Pick a released SHM slot (double-buffered).
	var slot *shmSlot
	s.mu.Lock()
	for _, cand := range s.slots {
		if cand != nil && !cand.busy {
			slot = cand
			slot.busy = true
			break
		}
	}
	s.mu.Unlock()
	if slot == nil {
		// Both buffers are still held by the compositor; skip this tick.
		return nil
	}

	if len(bgra) != len(slot.data) {
		s.mu.Lock()
		slot.busy = false
		s.mu.Unlock()
		return fmt.Errorf("wayland overlay: buffer size mismatch (%d != %d)", len(bgra), len(slot.data))
	}
	copy(slot.data, bgra)

	var enc wlEncoder
	enc.putUint32(slot.id)
	enc.putInt32(0)
	enc.putInt32(0)
	if err := s.send(s.wlSurfID, opSurfaceAttach, enc.b); err != nil {
		s.mu.Lock()
		slot.busy = false
		s.mu.Unlock()
		return err
	}

	enc.b = nil
	enc.putInt32(0)
	enc.putInt32(0)
	enc.putInt32(int32(w))
	enc.putInt32(int32(h))
	if err := s.send(s.wlSurfID, opSurfaceDamage, enc.b); err != nil {
		return err
	}
	return s.send(s.wlSurfID, opSurfaceCommit, nil)
}

func (s *waylandSurface) Hide() {
	s.teardownSurface()
	s.drainRetiredBuffers()
}

func (s *waylandSurface) Close() {
	s.teardownSurface()
	s.drainRetiredBuffers()
	_ = s.syncOutputs()
	if s.layerShellID != 0 && s.layerShellVer >= 3 {
		_ = s.send(s.layerShellID, opLayerShellDestroy, nil)
	}
	s.mu.Lock()
	outs := make([]*wlOutputInfo, 0, len(s.outputs))
	for _, o := range s.outputs {
		outs = append(outs, o)
	}
	s.mu.Unlock()
	for _, o := range outs {
		if o.version >= 3 {
			_ = s.send(o.id, opOutputRelease, nil)
		}
	}
	_ = s.conn.Close()
	<-s.readerDone
}

func (s *waylandSurface) allocBuffers(w, h int) error {
	s.freeBuffers(false)

	stride := w * 4
	frameBytes := stride * h
	totalBytes := frameBytes * len(s.slots)
	fd, mem, err := createShmFile(totalBytes)
	if err != nil {
		return fmt.Errorf("wayland overlay: shm: %w", err)
	}

	poolID := s.allocID()
	var enc wlEncoder
	enc.putUint32(poolID)
	enc.putInt32(int32(totalBytes))
	if err := s.send(s.shmID, opShmCreatePool, enc.b, fd); err != nil {
		_ = unix.Munmap(mem)
		_ = unix.Close(fd)
		return err
	}

	s.shmFD = fd
	s.shmMem = mem
	s.shmPoolID = poolID
	s.bufW, s.bufH = w, h

	for i := range s.slots {
		bufID := s.allocID()
		off := i * frameBytes
		enc.b = nil
		enc.putUint32(bufID)
		enc.putInt32(int32(off))
		enc.putInt32(int32(w))
		enc.putInt32(int32(h))
		enc.putInt32(int32(stride))
		enc.putUint32(wlShmFormatARGB8888)
		if err := s.send(poolID, opShmPoolCreateBuffer, enc.b); err != nil {
			s.freeBuffers(true)
			return err
		}
		slot := &shmSlot{
			id:   bufID,
			data: mem[off : off+frameBytes],
		}
		s.slots[i] = slot
		s.mu.Lock()
		s.buffers[bufID] = slot
		s.mu.Unlock()
	}
	return nil
}

// freeBuffers releases the current SHM buffers and pool. When force is false
// (resizing a live surface), still-busy wl_buffers are retired until the
// compositor emits wl_buffer.release instead of being destroyed in use.
func (s *waylandSurface) freeBuffers(force bool) {
	var destroyNow []uint32
	s.mu.Lock()
	for i, slot := range s.slots {
		if slot == nil {
			continue
		}
		delete(s.buffers, slot.id)
		if force || !slot.busy {
			destroyNow = append(destroyNow, slot.id)
		} else {
			s.retiredBufs[slot.id] = struct{}{}
		}
		s.slots[i] = nil
	}
	if force {
		for id := range s.retiredBufs {
			destroyNow = append(destroyNow, id)
			delete(s.retiredBufs, id)
		}
		destroyNow = append(destroyNow, s.readyDestroyBufs...)
		s.readyDestroyBufs = nil
	}
	s.mu.Unlock()

	for _, id := range destroyNow {
		_ = s.send(id, opBufferDestroy, nil)
	}
	// Per wl_shm_pool.destroy, destroying the pool and closing our local mapping
	// is valid even while buffers derived from it remain alive in the compositor.
	if s.shmPoolID != 0 {
		_ = s.send(s.shmPoolID, opShmPoolDestroy, nil)
		s.shmPoolID = 0
	}
	if s.shmMem != nil {
		_ = unix.Munmap(s.shmMem)
		s.shmMem = nil
	}
	if s.shmFD >= 0 {
		_ = unix.Close(s.shmFD)
		s.shmFD = -1
	}
	s.bufW, s.bufH = 0, 0
}

func (s *waylandSurface) teardownSurface() {
	s.mu.Lock()
	s.activeLayerSurf = 0
	s.activeWlSurf = 0
	s.surfaceClosed = false
	s.unackedConfigure = nil
	clear(s.activeOutputs)
	s.mu.Unlock()

	if s.layerSurfID != 0 {
		_ = s.send(s.layerSurfID, opLayerSurfaceDestroy, nil)
		s.layerSurfID = 0
	}
	if s.wlSurfID != 0 {
		_ = s.send(s.wlSurfID, opSurfaceDestroy, nil)
		s.wlSurfID = 0
	}
	s.configuredW, s.configuredH = 0, 0
	s.freeBuffers(true)
}

func (s *waylandSurface) markDead(err error) {
	s.mu.Lock()
	if s.fatalErr == nil && err != nil {
		s.fatalErr = err
	}
	s.mu.Unlock()
	s.deadOnce.Do(func() { close(s.deadCh) })
}

func (s *waylandSurface) reader() {
	defer close(s.readerDone)
	var (
		tmp   = make([]byte, 4096)
		oob   = make([]byte, 1024)
		rxBuf []byte
	)
	for {
		n, oobn, _, _, err := s.conn.ReadMsgUnix(tmp, oob)
		if oobn > 0 {
			closeOOBFDs(oob[:oobn])
		}
		if n > 0 {
			rxBuf = append(rxBuf, tmp[:n]...)
			consumed := 0
			for len(rxBuf)-consumed >= 8 {
				objID := binary.NativeEndian.Uint32(rxBuf[consumed : consumed+4])
				sizeOp := binary.NativeEndian.Uint32(rxBuf[consumed+4 : consumed+8])
				size := int(sizeOp >> 16)
				op := uint16(sizeOp & 0xFFFF)
				if size < 8 || size%4 != 0 {
					s.markDead(fmt.Errorf("wayland overlay: corrupt wire frame size %d", size))
					return
				}
				if len(rxBuf)-consumed < size {
					break
				}
				s.handleEvent(objID, op, rxBuf[consumed+8:consumed+size])
				consumed += size
			}
			if consumed > 0 {
				rem := copy(rxBuf, rxBuf[consumed:])
				rxBuf = rxBuf[:rem]
			}
		}
		if err != nil {
			s.markDead(err)
			return
		}
	}
}

func (s *waylandSurface) handleEvent(objID uint32, op uint16, payload []byte) {
	d := wlDecoder{b: payload}

	if objID == wlDisplayID {
		switch op {
		case evDisplayError:
			errObj, _ := d.uint32()
			code, _ := d.uint32()
			msg, _ := d.string()
			err := fmt.Errorf("wayland overlay: protocol error on object %d (code %d): %s", errObj, code, msg)
			fmt.Fprintln(os.Stderr, "[vole]", err)
			s.markDead(err)
		case evDisplayDeleteID:
			if id, ok := d.uint32(); ok {
				s.mu.Lock()
				s.freeIDs = append(s.freeIDs, id)
				s.mu.Unlock()
			}
		}
		return
	}

	if objID == s.registryID {
		switch op {
		case evRegistryGlobal:
			name, ok1 := d.uint32()
			iface, ok2 := d.string()
			ver, ok3 := d.uint32()
			if ok1 && ok2 && ok3 {
				s.mu.Lock()
				if iface == "wl_output" {
					s.pendingOutputs = append(s.pendingOutputs, wlGlobal{name: name, version: ver})
				} else {
					s.globals[iface] = wlGlobal{name: name, version: ver}
				}
				s.mu.Unlock()
			}
		case evRegistryGlobalRemove:
			if name, ok := d.uint32(); ok {
				s.mu.Lock()
				// Prune any unbound hotplug entry for this global.
				for i := 0; i < len(s.pendingOutputs); i++ {
					if s.pendingOutputs[i].name == name {
						s.pendingOutputs = append(s.pendingOutputs[:i], s.pendingOutputs[i+1:]...)
						break
					}
				}
				for id, o := range s.outputs {
					if o.globalName == name {
						delete(s.outputs, id)
						delete(s.activeOutputs, id)
						s.retiredOutputs = append(s.retiredOutputs, o)
						break
					}
				}
				s.mu.Unlock()
			}
		}
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// wl_callback.done
	if ch, ok := s.syncWaiters[objID]; ok && op == evCallbackDone {
		delete(s.syncWaiters, objID)
		close(ch)
		return
	}

	// wl_buffer.release
	if op == evBufferRelease {
		if slot, ok := s.buffers[objID]; ok {
			slot.busy = false
			return
		}
		if _, ok := s.retiredBufs[objID]; ok {
			delete(s.retiredBufs, objID)
			s.readyDestroyBufs = append(s.readyDestroyBufs, objID)
			return
		}
	}

	// zwlr_layer_surface_v1 events
	if objID != 0 && objID == s.activeLayerSurf {
		switch op {
		case evLayerSurfaceConfigure:
			serial, ok1 := d.uint32()
			w, ok2 := d.uint32()
			h, ok3 := d.uint32()
			if ok1 && ok2 && ok3 {
				cfg := wlConfigure{serial: serial, w: w, h: h}
				if s.cfgWaiter != nil {
					select {
					case s.cfgWaiter <- cfg:
					default:
						s.unackedConfigure = &cfg
					}
				} else {
					s.unackedConfigure = &cfg
				}
			}
		case evLayerSurfaceClosed:
			s.surfaceClosed = true
			if s.cfgWaiter != nil {
				close(s.cfgWaiter)
				s.cfgWaiter = nil
			}
		}
		return
	}

	// wl_surface.enter / leave
	if objID != 0 && objID == s.activeWlSurf {
		switch op {
		case evSurfaceEnter:
			if outID, ok := d.uint32(); ok {
				s.activeOutputs[outID] = struct{}{}
			}
		case evSurfaceLeave:
			if outID, ok := d.uint32(); ok {
				delete(s.activeOutputs, outID)
			}
		}
		return
	}

	// wl_output geometry / mode / scale
	if out, ok := s.outputs[objID]; ok {
		switch op {
		case evOutputGeometry:
			// x, y, physical_width, physical_height, subpixel, make, model, transform
			_, ok1 := d.int32()
			_, ok2 := d.int32()
			_, ok3 := d.int32()
			_, ok4 := d.int32()
			_, ok5 := d.int32()
			_, ok6 := d.string()
			_, ok7 := d.string()
			transform, ok8 := d.int32()
			if ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8 {
				out.transform = transform
			}
		case evOutputMode:
			flags, ok1 := d.uint32()
			w, ok2 := d.int32()
			h, ok3 := d.int32()
			_, ok4 := d.int32() // refresh
			if ok1 && ok2 && ok3 && ok4 && (flags&wlOutputCurrent) != 0 && w > 0 && h > 0 {
				out.physW = int(w)
				out.physH = int(h)
			}
		case evOutputScale:
			if factor, ok := d.int32(); ok && factor > 0 {
				out.scale = int(factor)
			}
		}
	}
}

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
