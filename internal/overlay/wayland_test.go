package overlay

import (
	"encoding/binary"
	"image"
	"math"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestActivityDotState_StaggeredWaveBounds(t *testing.T) {
	// Verify smooth bounded motion and staggered peaks across the 3 dots.
	peakTimes := make([]time.Duration, activityDotCount)
	peakVals := make([]float64, activityDotCount)
	for step := 0; step < 200; step++ {
		el := time.Duration(step) * 10 * time.Millisecond
		for i := 0; i < activityDotCount; i++ {
			dy, r, intensity := activityDotState(el, i)
			if dy > 0 || dy < -2.6 {
				t.Fatalf("t=%v dot=%d: dy=%v out of [-2.6, 0]", el, i, dy)
			}
			if r < 3.0 || r > 4.5 {
				t.Fatalf("t=%v dot=%d: r=%v out of [3.0, 4.5]", el, i, r)
			}
			if intensity < 0 || intensity > 1.0001 {
				t.Fatalf("t=%v dot=%d: intensity=%v out of [0, 1]", el, i, intensity)
			}
			if el < time.Second && intensity > peakVals[i] {
				peakVals[i] = intensity
				peakTimes[i] = el
			}
		}
	}
	for i := 0; i < activityDotCount; i++ {
		if peakVals[i] < 0.95 {
			t.Fatalf("dot %d never reached near-full intensity (max=%v)", i, peakVals[i])
		}
		if i > 0 && peakTimes[i] <= peakTimes[i-1] {
			t.Fatalf("expected dot %d peak (%v) after dot %d peak (%v)", i, peakTimes[i], i-1, peakTimes[i-1])
		}
	}
}

func TestDrawRecording_PostProcessingAnimatesAcrossTime(t *testing.T) {
	o := &Overlay{
		img: image.NewNRGBA(image.Rect(0, 0, winW, winH)),
		buf: make([]byte, winW*winH*4),
	}
	// Render two different animation instants in ModePostProcessing and assert
	// the pixel buffers differ (dots move/pulse).
	clear(o.img.Pix)
	o.drawRecording(0, "ru", 0, ModePostProcessing, 100*time.Millisecond)
	snap1 := append([]byte(nil), o.img.Pix...)

	clear(o.img.Pix)
	o.drawRecording(0, "ru", 0, ModePostProcessing, 450*time.Millisecond)
	snap2 := o.img.Pix

	diffs := 0
	for i := range snap1 {
		if snap1[i] != snap2[i] {
			diffs++
		}
	}
	if diffs == 0 {
		t.Fatal("ModePostProcessing rendered identical frames at 100ms and 450ms; expected dot animation")
	}
}

func TestWaylandWireRoundtrip(t *testing.T) {
	var enc wlEncoder
	enc.putUint32(42)
	enc.putInt32(-1)
	enc.putString("zwlr_layer_shell_v1")
	enc.putString("vole")
	enc.putString("")

	msg, err := buildMsg(7, 3, enc.b)
	if err != nil {
		t.Fatalf("buildMsg: %v", err)
	}
	if len(msg)%4 != 0 {
		t.Fatalf("wire message not 4-byte aligned: %d", len(msg))
	}
	gotObj := binary.NativeEndian.Uint32(msg[0:4])
	sizeOp := binary.NativeEndian.Uint32(msg[4:8])
	if gotObj != 7 || int(sizeOp>>16) != len(msg) || uint16(sizeOp&0xFFFF) != 3 {
		t.Fatalf("unexpected header: obj=%d size=%d op=%d", gotObj, sizeOp>>16, sizeOp&0xFFFF)
	}

	d := wlDecoder{b: msg[8:]}
	u, ok := d.uint32()
	if !ok || u != 42 {
		t.Fatalf("uint32 = %d, %v", u, ok)
	}
	iv, ok := d.int32()
	if !ok || iv != -1 {
		t.Fatalf("int32 = %d, %v", iv, ok)
	}
	s1, ok := d.string()
	if !ok || s1 != "zwlr_layer_shell_v1" {
		t.Fatalf("string 1 = %q, %v", s1, ok)
	}
	s2, ok := d.string()
	if !ok || s2 != "vole" {
		t.Fatalf("string 2 = %q, %v", s2, ok)
	}
	s3, ok := d.string()
	if !ok || s3 != "" {
		t.Fatalf("string 3 = %q, %v", s3, ok)
	}
	if len(d.b) != 0 {
		t.Fatalf("trailing undecoded bytes: %d", len(d.b))
	}
}

// mockWaylandCompositor implements the minimal subset of wl_display,
// wl_registry, wl_compositor, wl_shm, wl_output, and zwlr_layer_shell_v1 over a
// real Unix domain socket to test waylandSurface end-to-end under -race.
type mockWaylandCompositor struct {
	t               *testing.T
	ln              *net.UnixListener
	advertiseShell  bool
	mu              sync.Mutex
	commits         int
	attaches        int
	ackConfigures   int
	lastLayerW      uint32
	lastLayerH      uint32
	lastAnchor      uint32
	lastExclZone    int32
	lastMarginTop   int32
	lastKbdInteract uint32
	done            chan struct{}
}

func startMockWaylandCompositor(t *testing.T, sockPath string, advertiseShell bool) *mockWaylandCompositor {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	m := &mockWaylandCompositor{
		t:              t,
		ln:             ln,
		advertiseShell: advertiseShell,
		done:           make(chan struct{}),
	}
	go m.serve()
	return m
}

func (m *mockWaylandCompositor) close() {
	_ = m.ln.Close()
	<-m.done
}

func (m *mockWaylandCompositor) sendEv(conn *net.UnixConn, objID uint32, op uint16, payload []byte) {
	msg, err := buildMsg(objID, op, payload)
	if err != nil {
		return
	}
	_ = writeMsg(conn, msg)
}

func (m *mockWaylandCompositor) serve() {
	defer close(m.done)
	conn, err := m.ln.AcceptUnix()
	if err != nil {
		return
	}
	defer conn.Close()

	var (
		registryID   uint32
		compositorID uint32
		shmID        uint32
		shellID      uint32
		outputID     uint32
		surfID       uint32
		layerSurfID  uint32
		poolID       uint32
		pendingBufID uint32
		wantW, wantH uint32
		needConfig   bool
		serial       uint32 = 100
		tmp                 = make([]byte, 4096)
		oob                 = make([]byte, 1024)
		rx           []byte
	)

	for {
		n, oobn, _, _, err := conn.ReadMsgUnix(tmp, oob)
		if oobn > 0 {
			closeOOBFDs(oob[:oobn])
		}
		if n > 0 {
			rx = append(rx, tmp[:n]...)
			consumed := 0
			for len(rx)-consumed >= 8 {
				objID := binary.NativeEndian.Uint32(rx[consumed : consumed+4])
				sizeOp := binary.NativeEndian.Uint32(rx[consumed+4 : consumed+8])
				size := int(sizeOp >> 16)
				op := uint16(sizeOp & 0xFFFF)
				if size < 8 || len(rx)-consumed < size {
					break
				}
				d := wlDecoder{b: rx[consumed+8 : consumed+size]}
				consumed += size

				switch objID {
				case wlDisplayID:
					switch op {
					case opDisplaySync:
						cbID, _ := d.uint32()
						var enc wlEncoder
						enc.putUint32(1)
						m.sendEv(conn, cbID, evCallbackDone, enc.b)
						enc.b = nil
						enc.putUint32(cbID)
						m.sendEv(conn, wlDisplayID, evDisplayDeleteID, enc.b)
					case opDisplayGetRegistry:
						registryID, _ = d.uint32()
						emitGlobal := func(name uint32, iface string, ver uint32) {
							var enc wlEncoder
							enc.putUint32(name)
							enc.putString(iface)
							enc.putUint32(ver)
							m.sendEv(conn, registryID, evRegistryGlobal, enc.b)
						}
						emitGlobal(1, "wl_compositor", 6)
						emitGlobal(2, "wl_shm", 2)
						emitGlobal(3, "wl_output", 4)
						if m.advertiseShell {
							emitGlobal(4, "zwlr_layer_shell_v1", 5)
						}
					}
				case registryID:
					if op == opRegistryBind {
						name, _ := d.uint32()
						iface, _ := d.string()
						_, _ = d.uint32() // version
						newID, _ := d.uint32()
						switch iface {
						case "wl_compositor":
							compositorID = newID
						case "wl_shm":
							shmID = newID
						case "zwlr_layer_shell_v1":
							shellID = newID
						case "wl_output":
							_ = name
							outputID = newID
							var enc wlEncoder
							enc.putUint32(wlOutputCurrent)
							enc.putInt32(1280)
							enc.putInt32(800)
							enc.putInt32(60000)
							m.sendEv(conn, outputID, evOutputMode, enc.b)
							enc.b = nil
							enc.putInt32(1)
							m.sendEv(conn, outputID, evOutputScale, enc.b)
						}
					}
				case compositorID:
					if op == opCompositorCreateSurface {
						surfID, _ = d.uint32()
					}
				case shmID:
					if op == opShmCreatePool {
						poolID, _ = d.uint32()
					}
				case poolID:
					// create_buffer / destroy handled seamlessly
				case shellID:
					if op == opLayerShellGetLayerSurface {
						layerSurfID, _ = d.uint32()
						needConfig = true
					}
				case layerSurfID:
					switch op {
					case opLayerSurfaceSetSize:
						w, _ := d.uint32()
						h, _ := d.uint32()
						wantW, wantH = w, h
						needConfig = true
						m.mu.Lock()
						m.lastLayerW, m.lastLayerH = w, h
						m.mu.Unlock()
					case opLayerSurfaceSetAnchor:
						a, _ := d.uint32()
						m.mu.Lock()
						m.lastAnchor = a
						m.mu.Unlock()
					case opLayerSurfaceSetExclusiveZone:
						z, _ := d.int32()
						m.mu.Lock()
						m.lastExclZone = z
						m.mu.Unlock()
					case opLayerSurfaceSetMargin:
						top, _ := d.int32()
						m.mu.Lock()
						m.lastMarginTop = top
						m.mu.Unlock()
					case opLayerSurfaceSetKeyboardInteractive:
						ki, _ := d.uint32()
						m.mu.Lock()
						m.lastKbdInteract = ki
						m.mu.Unlock()
					case opLayerSurfaceAckConfigure:
						m.mu.Lock()
						m.ackConfigures++
						m.mu.Unlock()
					case opLayerSurfaceDestroy:
						var enc wlEncoder
						enc.putUint32(layerSurfID)
						m.sendEv(conn, wlDisplayID, evDisplayDeleteID, enc.b)
						layerSurfID = 0
					}
				case surfID:
					switch op {
					case opSurfaceAttach:
						bufID, _ := d.uint32()
						pendingBufID = bufID
						m.mu.Lock()
						m.attaches++
						m.mu.Unlock()
					case opSurfaceCommit:
						m.mu.Lock()
						m.commits++
						m.mu.Unlock()
						if needConfig && layerSurfID != 0 {
							needConfig = false
							serial++
							var enc wlEncoder
							enc.putUint32(serial)
							enc.putUint32(wantW)
							enc.putUint32(wantH)
							m.sendEv(conn, layerSurfID, evLayerSurfaceConfigure, enc.b)
							if outputID != 0 {
								enc.b = nil
								enc.putUint32(outputID)
								m.sendEv(conn, surfID, evSurfaceEnter, enc.b)
							}
						}
						if pendingBufID != 0 {
							m.sendEv(conn, pendingBufID, evBufferRelease, nil)
							pendingBufID = 0
						}
					case opSurfaceDestroy:
						var enc wlEncoder
						enc.putUint32(surfID)
						m.sendEv(conn, wlDisplayID, evDisplayDeleteID, enc.b)
						surfID = 0
					}
				}
			}
			if consumed > 0 {
				rem := copy(rx, rx[consumed:])
				rx = rx[:rem]
			}
		}
		if err != nil {
			return
		}
	}
}

func TestWaylandOverlay_LifecycleAndResize(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "wayland-test")
	comp := startMockWaylandCompositor(t, sockPath, true)
	defer comp.close()

	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")

	ov, err := NewWayland(Options{ShowTranscript: true, MaxWidth: 640, MaxLines: 3})
	if err != nil {
		t.Fatalf("NewWayland: %v", err)
	}
	defer ov.Close()

	if mw := ov.surf.MonitorWidth(); mw != 1280 {
		t.Fatalf("MonitorWidth() = %d, want 1280", mw)
	}

	ov.Show("ru")
	ov.SetLevel(0.2)
	time.Sleep(80 * time.Millisecond)

	// Trigger transcript growth (resize) and post-processing animation.
	ov.SetTranscript("Проверка нативного оверлея Wayland на Steam Deck", " хвост")
	time.Sleep(100 * time.Millisecond)
	ov.SetMode(ModePostProcessing)
	time.Sleep(100 * time.Millisecond)

	ov.Toast("Copied to clipboard")
	time.Sleep(80 * time.Millisecond)

	ov.Hide()
	time.Sleep(60 * time.Millisecond)

	comp.mu.Lock()
	defer comp.mu.Unlock()
	if comp.ackConfigures < 2 {
		t.Fatalf("expected at least 2 ack_configure (show + resize/toast), got %d", comp.ackConfigures)
	}
	if comp.attaches < 3 {
		t.Fatalf("expected multiple SHM buffer attaches, got %d", comp.attaches)
	}
	if comp.lastAnchor != wlrAnchorTop {
		t.Fatalf("anchor = %d, want %d (top)", comp.lastAnchor, wlrAnchorTop)
	}
	if comp.lastExclZone != -1 {
		t.Fatalf("exclusive_zone = %d, want -1", comp.lastExclZone)
	}
	if comp.lastMarginTop != topMargin {
		t.Fatalf("margin top = %d, want %d", comp.lastMarginTop, topMargin)
	}
	if comp.lastKbdInteract != 0 {
		t.Fatalf("keyboard_interactivity = %d, want 0", comp.lastKbdInteract)
	}
	if math.IsNaN(float64(comp.commits)) || comp.commits < 4 {
		t.Fatalf("expected >=4 commits, got %d", comp.commits)
	}
}

func TestWaylandOverlay_UnsupportedCompositorErrorsCleanly(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "wayland-no-layer")
	comp := startMockWaylandCompositor(t, sockPath, false)
	defer comp.close()

	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-no-layer")

	ov, err := NewWayland(Options{ShowTranscript: true})
	if err == nil {
		ov.Close()
		t.Fatal("expected error when compositor lacks zwlr_layer_shell_v1")
	}
}

func TestWlOutputLogicalWidth_RotatedSteamDeck(t *testing.T) {
	// Steam Deck built-in panel: 800x1280 physical rotated 270° (transform=3).
	deck := wlOutputInfo{physW: 800, physH: 1280, transform: 3, scale: 1}
	if got := deck.logicalWidth(); got != 1280 {
		t.Fatalf("rotated Steam Deck logicalWidth() = %d, want 1280", got)
	}
	deckScaled := wlOutputInfo{physW: 800, physH: 1280, transform: 3, scale: 2}
	if got := deckScaled.logicalWidth(); got != 640 {
		t.Fatalf("rotated scaled logicalWidth() = %d, want 640", got)
	}
	landscape := wlOutputInfo{physW: 1920, physH: 1080, transform: 0, scale: 1}
	if got := landscape.logicalWidth(); got != 1920 {
		t.Fatalf("landscape logicalWidth() = %d, want 1920", got)
	}
}

type fakeSurface struct {
	mu     sync.Mutex
	shown  bool
	shows  int
	hides  int
	frames int
}

func (f *fakeSurface) Show(w, h int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown = true
	f.shows++
	return 1920, nil
}
func (f *fakeSurface) MonitorWidth() int { return 1920 }
func (f *fakeSurface) Present(bgra []byte, w, h int, resized bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames++
	return nil
}
func (f *fakeSurface) Hide() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown = false
	f.hides++
}
func (f *fakeSurface) Close() {}

func TestOverlay_VisGenPreventsStaleHideClobberingShow(t *testing.T) {
	fs := &fakeSurface{}
	ov := newOverlay(fs, Options{ShowTranscript: true})
	defer ov.Close()

	// Rapid alternating Show/Hide ending in Show must converge to visible.
	for i := 0; i < 20; i++ {
		ov.Show("ru")
		ov.Hide()
	}
	ov.Show("ru")
	time.Sleep(100 * time.Millisecond)

	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !fs.shown {
		t.Fatalf("expected overlay to stay visible after trailing Show (shows=%d hides=%d)", fs.shows, fs.hides)
	}
}

func TestLiveWaylandCompositor(t *testing.T) {
	if os.Getenv("VOLE_TEST_LIVE_WAYLAND") == "" {
		t.Skip("set VOLE_TEST_LIVE_WAYLAND=1 to run against a real Wayland compositor")
	}
	s, err := newWaylandSurface()
	if err != nil {
		t.Fatalf("newWaylandSurface: %v", err)
	}
	defer s.Close()

	monW, err := s.Show(winW, winH)
	if err != nil {
		t.Fatalf("Show(%d,%d): %v", winW, winH, err)
	}
	t.Logf("Show ok, monW=%d", monW)

	frame1 := make([]byte, winW*winH*4)
	if err := s.Present(frame1, winW, winH, false); err != nil {
		t.Fatalf("Present initial: %v", err)
	}
	if err := s.roundtrip(2 * time.Second); err != nil {
		t.Fatalf("roundtrip after initial Present: %v", err)
	}

	// Dynamic resize (transcript card growth).
	w2, h2 := 420, 112
	frame2 := make([]byte, w2*h2*4)
	if err := s.Present(frame2, w2, h2, true); err != nil {
		t.Fatalf("Present resized(%d,%d): %v", w2, h2, err)
	}
	if err := s.roundtrip(2 * time.Second); err != nil {
		t.Fatalf("roundtrip after resize Present: %v", err)
	}

	s.Hide()
	if err := s.roundtrip(2 * time.Second); err != nil {
		t.Fatalf("roundtrip after Hide: %v", err)
	}
}
