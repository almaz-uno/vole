package overlay

import (
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
)

const (
	// Keep each X11 PutImage request well below the 256 KiB uint16 length cap.
	maxPutImageBytes = 128 << 10
)

type x11Surface struct {
	conn             *xgb.Conn
	win              xproto.Window
	gc               xproto.Gcontext
	root             xproto.Window
	depth            byte
	screenW, screenH int
	hasRandr         bool // RandR available → center on the monitor under the cursor
	maxPutBytes      int  // per-strip PutImage cap clamped to X11 server MaximumRequestLength

	monX, monY int
	monW       int
}

var _ surface = (*x11Surface)(nil)

// New connects to the X server and creates a hidden ARGB indicator window with
// default options (transcript preview enabled).
func New() (*Overlay, error) {
	return NewWithOptions(Options{ShowTranscript: true})
}

// NewWithOptions connects to the X server and creates a hidden ARGB indicator
// window configured by opts.
func NewWithOptions(opts Options) (*Overlay, error) {
	surf, err := newX11Surface()
	if err != nil {
		return nil, err
	}
	return newOverlay(surf, opts), nil
}

func newX11Surface() (*x11Surface, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, err
	}
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)

	// 32-bit visual for true transparency; otherwise fall back to root.
	var vis xproto.Visualid
	var depth byte
	for _, d := range screen.AllowedDepths {
		if d.Depth == 32 && len(d.Visuals) > 0 {
			vis = d.Visuals[0].VisualId
			depth = 32
			break
		}
	}
	if depth == 0 {
		vis = screen.RootVisual
		depth = screen.RootDepth
	}

	cmap, _ := xproto.NewColormapId(conn)
	xproto.CreateColormap(conn, xproto.ColormapAllocNone, cmap, screen.Root, vis)

	win, _ := xproto.NewWindowId(conn)
	mask := uint32(xproto.CwBackPixel | xproto.CwBorderPixel |
		xproto.CwOverrideRedirect | xproto.CwColormap)
	vals := []uint32{0, 0, 1, uint32(cmap)} // transparent background, no border, override, colormap
	if err := xproto.CreateWindowChecked(conn, depth, win, screen.Root,
		0, 0, winW, winH, 0, xproto.WindowClassInputOutput, vis,
		mask, vals).Check(); err != nil {
		conn.Close()
		return nil, err
	}

	gc, _ := xproto.NewGcontextId(conn)
	xproto.CreateGC(conn, gc, xproto.Drawable(win), 0, nil)

	maxPut := maxPutImageBytes
	if srvMax := int(setup.MaximumRequestLength)*4 - 24; srvMax > 0 && srvMax < maxPut {
		maxPut = srvMax
	}

	return &x11Surface{
		conn:        conn,
		win:         win,
		gc:          gc,
		root:        screen.Root,
		depth:       depth,
		screenW:     int(screen.WidthInPixels),
		screenH:     int(screen.HeightInPixels),
		monW:        int(screen.WidthInPixels),
		hasRandr:    randr.Init(conn) == nil,
		maxPutBytes: maxPut,
	}, nil
}

func (s *x11Surface) Show(w, h int) (int, error) {
	s.monX, s.monY, s.monW, _ = s.currentMonitor()
	s.configureCentered(w, h)
	xproto.MapWindow(s.conn, s.win)
	xproto.ConfigureWindow(s.conn, s.win,
		xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove})
	return s.monW, nil
}

func (s *x11Surface) MonitorWidth() int {
	return s.monW
}

func (s *x11Surface) Present(bgra []byte, w, h int, resized bool) error {
	if resized {
		s.configureCentered(w, h)
	}
	stride := w * 4
	capBytes := s.maxPutBytes
	if capBytes <= 0 {
		capBytes = maxPutImageBytes
	}
	for _, st := range putImageStrips(w, h, capBytes) {
		data := bgra[st.y*stride : (st.y+st.h)*stride]
		xproto.PutImage(s.conn, xproto.ImageFormatZPixmap, xproto.Drawable(s.win), s.gc,
			uint16(w), uint16(st.h), 0, int16(st.y), 0, s.depth, data)
	}
	return nil
}

func (s *x11Surface) Hide() {
	xproto.UnmapWindow(s.conn, s.win)
}

func (s *x11Surface) Close() {
	xproto.DestroyWindow(s.conn, s.win)
	s.conn.Close()
}

// configureCentered repositions and resizes the X11 window centered near the
// top of the active monitor so widening the card never shifts the pill.
func (s *x11Surface) configureCentered(w, h int) {
	x := s.monX + (s.monW-w)/2
	if x < s.monX {
		x = s.monX
	}
	y := s.monY + topMargin
	xproto.ConfigureWindow(s.conn, s.win,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight,
		[]uint32{uint32(x), uint32(y), uint32(w), uint32(h)})
}

// currentMonitor returns the geometry of the monitor under the mouse pointer —
// the X "screen" can span several physical monitors, so centering on its full
// width lands the overlay on the seam between them. Falls back to the primary
// monitor, then to the whole virtual screen.
func (s *x11Surface) currentMonitor() (x, y, w, h int) {
	x, y, w, h = 0, 0, s.screenW, s.screenH
	if !s.hasRandr {
		return
	}
	rep, err := randr.GetMonitors(s.conn, s.root, true).Reply()
	if err != nil || len(rep.Monitors) == 0 {
		return
	}
	px, py := -1, -1
	if p, err := xproto.QueryPointer(s.conn, s.root).Reply(); err == nil {
		px, py = int(p.RootX), int(p.RootY)
	}
	var primary *randr.MonitorInfo
	for i := range rep.Monitors {
		m := &rep.Monitors[i]
		if int(m.X) <= px && px < int(m.X)+int(m.Width) &&
			int(m.Y) <= py && py < int(m.Y)+int(m.Height) {
			return int(m.X), int(m.Y), int(m.Width), int(m.Height)
		}
		if m.Primary {
			primary = m
		}
	}
	if primary != nil {
		return int(primary.X), int(primary.Y), int(primary.Width), int(primary.Height)
	}
	m := &rep.Monitors[0]
	return int(m.X), int(m.Y), int(m.Width), int(m.Height)
}

type imageStrip struct {
	y, h int
}

// putImageStrips partitions an h-row image of width w (4 Bpp) into horizontal
// strips whose payload fits within maxBytes.
func putImageStrips(w, h, maxBytes int) []imageStrip {
	if w <= 0 || h <= 0 {
		return nil
	}
	stride := w * 4
	rowsPerStrip := maxBytes / stride
	if rowsPerStrip < 1 {
		rowsPerStrip = 1
	}
	var out []imageStrip
	for y := 0; y < h; y += rowsPerStrip {
		sh := rowsPerStrip
		if y+sh > h {
			sh = h - y
		}
		out = append(out, imageStrip{y: y, h: sh})
	}
	return out
}
