// Package overlay is a floating indicator centered near the top of the screen:
// a borderless ARGB32 override-redirect window (transparency via the compositor)
// that draws a rounded panel with a status icon, a VU meter, and a language
// label while recording. After a tray-click dictation it also shows a brief,
// fading "copied to clipboard" toast in the same place.
//
// All rendering goes into an image.NRGBA and is blitted to the window via PutImage.
// The X11 connection is not thread-safe, so all requests run from the loop goroutine.
package overlay

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/almaz-uno/vole/internal/platform"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Mode is the indicator state. It aliases platform.Mode so *Overlay satisfies
// platform.Indicator directly.
type Mode = platform.Mode

const (
	ModeHidden         = platform.ModeHidden
	ModeRecording      = platform.ModeRecording
	ModeProcessing     = platform.ModeProcessing
	ModePostProcessing = platform.ModePostProcessing
	ModeDownloading    = platform.ModeDownloading
	ModeToast          = platform.ModeToast
)

var _ platform.Indicator = (*Overlay)(nil)

const (
	winW, winH  = 188, 46
	radius      = 12.0
	vuSegments  = 12
	levelGain   = 8.0
	topMargin   = 48 // px below the top screen edge (the overlay is centered-top)
	toastH      = 40 // height of the "copied" toast panel
	toastPad    = 16 // horizontal padding inside the toast
	toastDur    = 1900 * time.Millisecond
	toastFade   = 1400 * time.Millisecond // the toast starts fading out after this
	framePeriod = 33 * time.Millisecond

	// Transcript card shown below the indicator pill when live text is present.
	cardGap          = 6         // transparent vertical gap between the pill and the card
	cardPadX         = 14        // horizontal padding inside the transcript card
	cardPadY         = 9         // vertical padding inside the transcript card
	cardMinW         = 260       // minimum card width once text appears
	defaultMaxW      = 640       // default maximum card width (clamped to monitorW - 80)
	defaultMaxLine   = 3         // default maximum visible lines in the transcript card
	monitorMargin    = 80        // keep at least this much horizontal margin on the monitor
	maxPutImageBytes = 128 << 10 // keep each PutImage request well below X11's 256 KiB uint16 length cap
)

// Options configures optional overlay behavior. Zero values use defaults.
type Options struct {
	ShowTranscript bool // render live transcript below the indicator pill
	MaxWidth       int  // maximum width of the transcript card in pixels (<=0: default 640)
	MaxLines       int  // maximum visible lines in the transcript card (<=0: default 3)
}

var (
	colBG      = color.NRGBA{30, 30, 46, 235}
	colRec     = color.NRGBA{229, 57, 53, 255}
	colProc    = color.NRGBA{255, 179, 0, 255}
	colPost    = color.NRGBA{33, 150, 243, 255} // blue — post-processing hook
	colText    = color.NRGBA{239, 240, 241, 255}
	colPending = color.NRGBA{166, 173, 200, 255} // muted — mutable streaming tail
	colOK      = color.NRGBA{76, 175, 80, 255}   // green check mark for the toast
	colVUoff   = color.NRGBA{58, 58, 78, 255}
	colVUlo    = color.NRGBA{76, 175, 80, 255}
	colVUmid   = color.NRGBA{255, 193, 7, 255}
	colVUhi    = color.NRGBA{229, 57, 53, 255}

	fontPaths = []string{
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/TTF/DejaVuSans.ttf",
		"/usr/share/fonts/dejavu-sans-fonts/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
		"/usr/share/fonts/liberation-sans/LiberationSans-Regular.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
		"/usr/share/fonts/noto/NotoSans-Regular.ttf",
	}
)

// Overlay is the managed indicator. Created with New or NewWithOptions,
// released with Close.
type Overlay struct {
	conn             *xgb.Conn
	win              xproto.Window
	gc               xproto.Gcontext
	root             xproto.Window
	depth            byte
	face             font.Face
	faceSmall        font.Face
	screenW, screenH int
	hasRandr         bool // RandR available → center on the monitor under the cursor
	maxPutBytes      int  // per-strip PutImage cap clamped to X11 server MaximumRequestLength

	showTranscript bool
	maxCardW       int
	maxLines       int

	// Owned exclusively by loop goroutine.
	img          *image.NRGBA
	buf          []byte
	mapped       bool
	monX, monY   int
	monW         int
	peakW, peakH int // monotonic high-water size for the current dictation
	curLines     []styledLine

	mu        sync.Mutex
	mode      Mode
	lang      string
	level     float64
	progress  float64 // download progress [0,1]
	label     string  // download label (model name)
	toastText string  // toast text (ModeToast)
	toastAt   time.Time
	confirmed string // finalized transcript prefix
	pending   string // mutable streaming tail
	txDirty   bool   // transcript changed since last layout

	cmd       chan func()
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New connects to the X server and creates a hidden ARGB indicator window with
// default options (transcript preview enabled).
func New() (*Overlay, error) {
	return NewWithOptions(Options{ShowTranscript: true})
}

// NewWithOptions connects to the X server and creates a hidden ARGB indicator
// window configured by opts.
func NewWithOptions(opts Options) (*Overlay, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, err
	}
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)

	// 32-bit visual for true transparency; otherwise fall back to root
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

	maxW := opts.MaxWidth
	if maxW <= 0 {
		maxW = defaultMaxW
	}
	maxLn := opts.MaxLines
	if maxLn <= 0 {
		maxLn = defaultMaxLine
	}

	maxPut := maxPutImageBytes
	if srvMax := int(setup.MaximumRequestLength)*4 - 24; srvMax > 0 && srvMax < maxPut {
		maxPut = srvMax
	}

	o := &Overlay{
		conn: conn, win: win, gc: gc, root: screen.Root, depth: depth,
		screenW: int(screen.WidthInPixels), screenH: int(screen.HeightInPixels),
		monW:           int(screen.WidthInPixels),
		hasRandr:       randr.Init(conn) == nil, // for per-monitor centering on a multi-head X screen
		maxPutBytes:    maxPut,
		showTranscript: opts.ShowTranscript,
		maxCardW:       maxW,
		maxLines:       maxLn,
		img:            image.NewNRGBA(image.Rect(0, 0, winW, winH)),
		buf:            make([]byte, winW*winH*4),
		cmd:            make(chan func(), 16),
		quit:           make(chan struct{}),
		done:           make(chan struct{}),
	}
	o.loadFont()
	go o.loop()
	return o, nil
}

func (o *Overlay) loadFont() {
	for _, p := range fontPaths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		ft, err := opentype.Parse(b)
		if err != nil {
			continue
		}
		face, err := opentype.NewFace(ft, &opentype.FaceOptions{
			Size: 15, DPI: 96, Hinting: font.HintingFull,
		})
		if err != nil {
			continue
		}
		o.face = face
		if small, err := opentype.NewFace(ft, &opentype.FaceOptions{
			Size: 13.5, DPI: 96, Hinting: font.HintingFull,
		}); err == nil {
			o.faceSmall = small
		} else {
			o.faceSmall = face
		}
		return
	}
}

func (o *Overlay) loop() {
	tick := time.NewTicker(framePeriod)
	defer func() {
		tick.Stop()
		// All X11 calls stay on this goroutine (X11/xgb is not thread-safe).
		xproto.DestroyWindow(o.conn, o.win)
		o.conn.Close()
		close(o.done)
	}()
	for {
		select {
		case f := <-o.cmd:
			f()
		case <-tick.C:
			if !o.mapped {
				continue
			}
			o.mu.Lock()
			mode, at := o.mode, o.toastAt
			expired := mode == ModeToast && time.Since(at) >= toastDur
			if expired {
				o.mode = ModeHidden
			}
			o.mu.Unlock()
			switch {
			case expired:
				o.mapped = false
				o.peakW, o.peakH = 0, 0
				o.curLines = nil
				xproto.UnmapWindow(o.conn, o.win)
			case mode == ModeHidden:
				// nothing to draw
			default:
				o.draw()
			}
		case <-o.quit:
			return
		}
	}
}

func (o *Overlay) post(fn func()) {
	select {
	case o.cmd <- fn:
	case <-o.quit:
	}
}

// Show displays the indicator (centered-top) in recording mode.
func (o *Overlay) Show(lang string) {
	o.mu.Lock()
	o.mode = ModeRecording
	o.lang = lang
	o.level = 0
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		if o.mode == ModeHidden || o.mode == ModeToast || o.mode == ModeDownloading {
			o.mu.Unlock()
			return
		}
		if o.confirmed != "" || o.pending != "" {
			o.txDirty = true
		}
		o.mu.Unlock()
		o.peakW, o.peakH = 0, 0
		o.curLines = nil
		o.show(winW, winH)
	})
}

// SetTranscript updates the live transcript displayed below the indicator pill.
// Non-blocking: the loop goroutine re-lays out and resizes the window on its
// next tick so high-frequency streaming updates cannot stall the caller.
func (o *Overlay) SetTranscript(confirmed, pending string) {
	if !o.showTranscript {
		return
	}
	o.mu.Lock()
	if o.confirmed != confirmed || o.pending != pending {
		o.confirmed = confirmed
		o.pending = pending
		o.txDirty = true
	}
	o.mu.Unlock()
}

// SetLevel updates the signal level [0,1] for the VU meter.
func (o *Overlay) SetLevel(l float64) {
	o.mu.Lock()
	o.level = l
	o.mu.Unlock()
}

// SetLang changes the language label on the fly (Shift toggling during recording).
func (o *Overlay) SetLang(lang string) {
	o.mu.Lock()
	o.lang = lang
	o.mu.Unlock()
}

// ShowDownload displays the indicator in download mode with the given label.
func (o *Overlay) ShowDownload(label string) {
	o.mu.Lock()
	o.mode = ModeDownloading
	o.label = label
	o.progress = 0
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		active := o.mode == ModeDownloading
		o.mu.Unlock()
		if !active {
			return
		}
		o.peakW, o.peakH = 0, 0
		o.curLines = nil
		o.show(winW, winH)
	})
}

// SetProgress updates the download progress [0,1].
func (o *Overlay) SetProgress(frac float64) {
	o.mu.Lock()
	o.progress = frac
	o.mu.Unlock()
}

// SetMode switches the mode (for example, to transcribing).
func (o *Overlay) SetMode(m Mode) {
	o.mu.Lock()
	o.mode = m
	o.mu.Unlock()
}

// Toast shows a brief, fading "copied to clipboard" confirmation centered-top.
// It dismisses itself after toastDur (see loop).
func (o *Overlay) Toast(text string) {
	now := time.Now()
	o.mu.Lock()
	o.mode = ModeToast
	o.toastText = text
	o.toastAt = now
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		active := o.mode == ModeToast && o.toastAt.Equal(now)
		o.mu.Unlock()
		if !active {
			return
		}
		o.peakW, o.peakH = 0, 0
		o.curLines = nil
		w, h := o.toastSize(text)
		o.show(w, h)
	})
}

// Hide hides the indicator.
func (o *Overlay) Hide() {
	o.mu.Lock()
	o.mode = ModeHidden
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mapped = false
		o.peakW, o.peakH = 0, 0
		o.curLines = nil
		xproto.UnmapWindow(o.conn, o.win)
	})
}

// Close shuts down the loop goroutine (which destroys the X11 window and closes
// the connection on its own thread) and waits until cleanup finishes.
func (o *Overlay) Close() {
	o.closeOnce.Do(func() {
		close(o.quit)
		<-o.done
	})
}

// show resizes the backing image/window to w×h, centers it near the top of the
// monitor under the pointer, maps it above other windows, and draws the current
// state. Runs on the loop goroutine (it touches conn and img/buf).
func (o *Overlay) show(w, h int) {
	o.monX, o.monY, o.monW, _ = o.currentMonitor()
	o.resizeAndCenter(w, h)
	xproto.MapWindow(o.conn, o.win)
	xproto.ConfigureWindow(o.conn, o.win,
		xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove})
	o.mapped = true
	o.draw()
}

// resizeAndCenter updates the backing buffer and repositions the window centered
// on the active monitor. Keeps the top-center anchor invariant so the indicator
// pill does not shift horizontally as the transcript card widens below it.
func (o *Overlay) resizeAndCenter(w, h int) {
	o.resizeBuf(w, h)
	x := o.monX + (o.monW-w)/2
	if x < o.monX {
		x = o.monX
	}
	y := o.monY + topMargin
	xproto.ConfigureWindow(o.conn, o.win,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight,
		[]uint32{uint32(x), uint32(y), uint32(w), uint32(h)})
}

// currentMonitor returns the geometry of the monitor under the mouse pointer —
// the X "screen" can span several physical monitors, so centering on its full
// width lands the overlay on the seam between them. Falls back to the primary
// monitor, then to the whole virtual screen.
func (o *Overlay) currentMonitor() (x, y, w, h int) {
	x, y, w, h = 0, 0, o.screenW, o.screenH
	if !o.hasRandr {
		return
	}
	rep, err := randr.GetMonitors(o.conn, o.root, true).Reply()
	if err != nil || len(rep.Monitors) == 0 {
		return
	}
	px, py := -1, -1
	if p, err := xproto.QueryPointer(o.conn, o.root).Reply(); err == nil {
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

// resizeBuf reallocates the backing image/buffer when the panel size changes.
// Called only from the loop goroutine, which owns img/buf.
func (o *Overlay) resizeBuf(w, h int) {
	if o.img.Rect.Dx() == w && o.img.Rect.Dy() == h {
		return
	}
	o.img = image.NewNRGBA(image.Rect(0, 0, w, h))
	o.buf = make([]byte, w*h*4)
}

// toastSize measures the toast panel for text (loop goroutine: it uses the face).
func (o *Overlay) toastSize(text string) (int, int) {
	if o.face == nil {
		return winW, toastH
	}
	tw := font.MeasureString(o.face, "✓  "+text).Round()
	return tw + 2*toastPad, toastH
}

func (o *Overlay) draw() {
	if !o.mapped {
		return
	}
	o.mu.Lock()
	mode, lang, level, progress, label := o.mode, o.lang, o.level, o.progress, o.label
	toastText, toastAt := o.toastText, o.toastAt
	confirmed, pending, txDirty := o.confirmed, o.pending, o.txDirty
	if txDirty {
		o.txDirty = false
	}
	o.mu.Unlock()

	if mode == ModeHidden {
		return
	}

	var resizeTarget [2]int
	if txDirty && mode != ModeToast && mode != ModeDownloading {
		resizeTarget = o.relayoutTranscript(confirmed, pending)
	} else if mode != ModeToast && mode != ModeDownloading && (o.img.Rect.Dx() < winW || o.img.Rect.Dy() < winH) {
		// Guard against SetMode(ModeProcessing) arriving while the window is
		// still sized to a narrower/shorter Toast.
		resizeTarget = [2]int{winW, winH}
	}

	if resizeTarget[0] > 0 && resizeTarget[1] > 0 {
		o.resizeBuf(resizeTarget[0], resizeTarget[1])
	}

	w, h := o.img.Rect.Dx(), o.img.Rect.Dy()
	clear(o.img.Pix) // transparent canvas

	switch mode {
	case ModeDownloading:
		fillRoundRect(o.img, 0, 0, w, h, radius, colBG)
		o.drawDownload(label, progress)
	case ModeToast:
		// the toast fades its whole panel out over its last stretch
		fade := 1.0
		if el := time.Since(toastAt); el > toastFade {
			fade = clamp(1-float64(el-toastFade)/float64(toastDur-toastFade), 0, 1)
		}
		bg := colBG
		bg.A = uint8(float64(bg.A) * fade)
		fillRoundRect(o.img, 0, 0, w, h, radius, bg)
		o.drawToast(w, h, toastText, fade)
	default: // recording / processing / post-processing
		// Draw the indicator pill centered at the top so widening the card below
		// never shifts the pill on screen.
		pillX := (w - winW) / 2
		if pillX < 0 {
			pillX = 0
		}
		fillRoundRect(o.img, pillX, 0, winW, winH, radius, colBG)
		o.drawRecording(pillX, lang, level, mode)
		if len(o.curLines) > 0 && h > winH+cardGap {
			cardY := winH + cardGap
			cardH := h - cardY
			fillRoundRect(o.img, 0, cardY, w, cardH, radius, colBG)
			o.drawTranscript(cardY, cardH)
		}
	}

	// Render + premultiply BEFORE ConfigureWindow so the resize and the
	// PutImage strips arrive back-to-back with minimal blank flicker.
	o.prepareBuf()
	if resizeTarget[0] > 0 && resizeTarget[1] > 0 {
		o.configureCentered(resizeTarget[0], resizeTarget[1])
	}
	o.flushPrepared()
}

// configureCentered repositions and resizes the X11 window without reallocating
// o.img/o.buf (used by draw after rendering into the resized buffer).
func (o *Overlay) configureCentered(w, h int) {
	x := o.monX + (o.monW-w)/2
	if x < o.monX {
		x = o.monX
	}
	y := o.monY + topMargin
	xproto.ConfigureWindow(o.conn, o.win,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight,
		[]uint32{uint32(x), uint32(y), uint32(w), uint32(h)})
}

// relayoutTranscript wraps confirmed+pending into visible lines and returns a
// non-zero (w, h) target when the overlay window needs resizing. Within one
// dictation the size grows monotonically (reset on Show/Hide) so the card never
// jitters as words arrive; clearing the text shrinks back to the compact pill.
func (o *Overlay) relayoutTranscript(confirmed, pending string) [2]int {
	face := o.faceSmall
	if face == nil {
		face = o.face
	}
	if !o.showTranscript || face == nil || (strings.TrimSpace(confirmed) == "" && strings.TrimSpace(pending) == "") {
		o.curLines = nil
		o.peakW, o.peakH = 0, 0
		if o.img.Rect.Dx() != winW || o.img.Rect.Dy() != winH {
			return [2]int{winW, winH}
		}
		return [2]int{}
	}

	effMaxW := o.maxCardW
	if o.monW > 0 {
		limit := o.monW - monitorMargin
		if limit < winW {
			limit = o.monW
		}
		if effMaxW > limit {
			effMaxW = limit
		}
	}
	if effMaxW < winW {
		effMaxW = winW
	}

	lines, usedW := layoutTranscript(face, confirmed, pending, effMaxW-2*cardPadX, o.maxLines)
	o.curLines = lines
	if len(lines) == 0 {
		o.peakW, o.peakH = 0, 0
		if o.img.Rect.Dx() != winW || o.img.Rect.Dy() != winH {
			return [2]int{winW, winH}
		}
		return [2]int{}
	}

	cardW := usedW + 2*cardPadX
	if cardW < cardMinW && cardMinW <= effMaxW {
		cardW = cardMinW
	}
	if cardW > effMaxW {
		cardW = effMaxW
	}
	w := cardW
	if w < winW {
		w = winW
	}
	lineH := transcriptLineHeight(face)
	cardH := len(lines)*lineH + 2*cardPadY
	h := winH + cardGap + cardH

	if w < o.peakW {
		w = o.peakW
	} else {
		o.peakW = w
	}
	if h < o.peakH {
		h = o.peakH
	} else {
		o.peakH = h
	}

	if o.img.Rect.Dx() != w || o.img.Rect.Dy() != h {
		return [2]int{w, h}
	}
	return [2]int{}
}

// drawRecording renders the status icon, the VU meter, and the language label
// inside the indicator pill starting at pillX.
func (o *Overlay) drawRecording(pillX int, lang string, level float64, mode Mode) {
	// status icon on the left
	icon := colRec
	if mode == ModeProcessing {
		icon = colProc
	} else if mode == ModePostProcessing {
		icon = colPost
	}
	fillCircle(o.img, pillX+25, winH/2, 7.5, icon)

	// VU meter
	filled := int(clamp(level*levelGain, 0, 1) * vuSegments)
	const vx, vy, segW, segH, gap = 42, 17, 6, 12, 2
	for i := 0; i < vuSegments; i++ {
		c := colVUoff
		if i < filled {
			switch {
			case i >= vuSegments-2:
				c = colVUhi
			case i >= vuSegments-5:
				c = colVUmid
			default:
				c = colVUlo
			}
		}
		fillRoundRect(o.img, pillX+vx+i*(segW+gap), vy, segW, segH, 1.5, c)
	}

	// language label
	if o.face != nil && lang != "" {
		d := font.Drawer{
			Dst: o.img, Src: image.NewUniform(colText), Face: o.face,
			Dot: fixed.P(pillX+146, 30),
		}
		d.DrawString(strings.ToUpper(lang))
	}
}

// drawTranscript renders the wrapped transcript lines inside the card below
// the indicator pill.
func (o *Overlay) drawTranscript(cardY, cardH int) {
	face := o.faceSmall
	if face == nil {
		face = o.face
	}
	if face == nil || len(o.curLines) == 0 {
		return
	}
	m := face.Metrics()
	lineH := transcriptLineHeight(face)
	blockH := len(o.curLines) * lineH
	startY := cardY + (cardH-blockH)/2 + m.Ascent.Ceil()
	for i, ln := range o.curLines {
		dot := fixed.P(cardPadX, startY+i*lineH)
		for _, seg := range ln.segments {
			col := colText
			if seg.pending {
				col = colPending
			}
			d := font.Drawer{
				Dst: o.img, Src: image.NewUniform(col), Face: face, Dot: dot,
			}
			d.DrawString(seg.text)
			dot = d.Dot
		}
	}
}

// --- transcript line wrapping ---

type styledSeg struct {
	text    string
	pending bool
}

type styledLine struct {
	segments []styledSeg
	width    int
}

func transcriptLineHeight(face font.Face) int {
	h := face.Metrics().Height.Ceil() + 3
	if h < 18 {
		h = 18
	}
	return h
}

// layoutTranscript wraps confirmed and pending text to maxTextW pixels using
// face and returns at most maxLines trailing lines along with the maximum line
// width in pixels. When earlier lines are clipped, the first visible line is
// prefixed with "… ".
func layoutTranscript(face font.Face, confirmed, pending string, maxTextW, maxLines int) ([]styledLine, int) {
	if maxTextW <= 0 {
		maxTextW = 100
	}
	if maxLines <= 0 {
		maxLines = defaultMaxLine
	}
	measure := func(s string) int {
		return font.MeasureString(face, s).Ceil()
	}
	return layoutTranscriptMeasure(measure, confirmed, pending, maxTextW, maxLines)
}

// layoutTranscriptMeasure is the pure, font-independent wrapping core (tested
// directly without requiring a system TTF file).
func layoutTranscriptMeasure(measure func(string) int, confirmed, pending string, maxTextW, maxLines int) ([]styledLine, int) {
	tokens := tokenizeStyled(confirmed, pending)
	if len(tokens) == 0 {
		return nil, 0
	}

	var lines []styledLine
	var cur styledLine

	flush := func() {
		if len(cur.segments) > 0 {
			lines = append(lines, cur)
			cur = styledLine{}
		}
	}
	appendSeg := func(text string, isPending bool, w int) {
		if text == "" {
			return
		}
		if n := len(cur.segments); n > 0 && cur.segments[n-1].pending == isPending {
			cur.segments[n-1].text += text
		} else {
			cur.segments = append(cur.segments, styledSeg{text: text, pending: isPending})
		}
		cur.width += w
	}

	for _, tok := range tokens {
		if tok.isSpace {
			// Ignore leading whitespace on a fresh line.
			if len(cur.segments) == 0 {
				continue
			}
			w := measure(" ")
			if cur.width+w <= maxTextW {
				appendSeg(" ", tok.pending, w)
			} else {
				flush()
			}
			continue
		}

		// Logical word (may span confirmed+pending parts when a BPE token splits a word).
		w := measureLine(tok.parts, measure)
		if cur.width > 0 && cur.width+w > maxTextW {
			// Trim trailing space before wrapping.
			trimTrailingSpace(&cur, measure)
			flush()
		}
		if w <= maxTextW {
			for _, part := range tok.parts {
				appendSeg(part.text, part.pending, measure(part.text))
			}
			cur.width = measureLine(cur.segments, measure)
			continue
		}

		// Oversized single word (e.g. a long URL): break by runes while preserving styles.
		for _, part := range tok.parts {
			var chunk []rune
			for _, r := range part.text {
				cand := string(append(chunk, r))
				cw := measure(cand)
				if len(chunk) > 0 && cur.width+cw > maxTextW {
					s := string(chunk)
					appendSeg(s, part.pending, measure(s))
					flush()
					chunk = []rune{r}
				} else {
					chunk = append(chunk, r)
				}
			}
			if len(chunk) > 0 {
				s := string(chunk)
				appendSeg(s, part.pending, measure(s))
			}
		}
	}
	trimTrailingSpace(&cur, measure)
	flush()

	if len(lines) == 0 {
		return nil, 0
	}

	clipped := false
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
		clipped = true
	}
	if clipped {
		prefix := "… "
		pw := measure(prefix)
		first := &lines[0]
		// Prepend ellipsis and drop leading runes (plus any exposed leading
		// spaces) from the first line so width stays within maxTextW without
		// creating double spaces ("…  word").
		for first.width+pw > maxTextW && len(first.segments) > 0 {
			seg := &first.segments[0]
			rs := []rune(seg.text)
			if len(rs) <= 1 {
				first.segments = first.segments[1:]
			} else {
				seg.text = string(rs[1:])
			}
			trimLeadingSpace(first, measure)
			first.width = measureLine(first.segments, measure)
		}
		first.segments = append([]styledSeg{{text: prefix, pending: false}}, first.segments...)
		first.width = measureLine(first.segments, measure)
	}

	maxW := 0
	for _, ln := range lines {
		if ln.width > maxW {
			maxW = ln.width
		}
	}
	return lines, maxW
}

type styledToken struct {
	parts   []styledSeg
	pending bool
	isSpace bool
}

// tokenizeStyled splits confirmed and pending into alternating logical words
// and collapsed single-space separators. Adjacent non-space runs across the
// confirmed/pending boundary stay merged into one logical word so mid-word
// streaming splits never wrap across two lines.
func tokenizeStyled(confirmed, pending string) []styledToken {
	var out []styledToken
	emitRun := func(s string, isPending bool) {
		var word []rune
		flushWord := func() {
			if len(word) == 0 {
				return
			}
			part := styledSeg{text: string(word), pending: isPending}
			if len(out) > 0 && !out[len(out)-1].isSpace {
				out[len(out)-1].parts = append(out[len(out)-1].parts, part)
			} else {
				out = append(out, styledToken{parts: []styledSeg{part}, pending: isPending})
			}
			word = word[:0]
		}
		for _, r := range s {
			if unicode.IsSpace(r) {
				flushWord()
				if len(out) > 0 && !out[len(out)-1].isSpace {
					out = append(out, styledToken{pending: isPending, isSpace: true})
				}
				continue
			}
			word = append(word, r)
		}
		flushWord()
	}
	emitRun(confirmed, false)
	emitRun(pending, true)
	for len(out) > 0 && out[len(out)-1].isSpace {
		out = out[:len(out)-1]
	}
	return out
}

func trimLeadingSpace(ln *styledLine, measure func(string) int) {
	for len(ln.segments) > 0 {
		first := &ln.segments[0]
		trimmed := strings.TrimLeft(first.text, " ")
		if trimmed == first.text {
			return
		}
		if trimmed == "" {
			ln.segments = ln.segments[1:]
		} else {
			first.text = trimmed
		}
		ln.width = measureLine(ln.segments, measure)
	}
}

func trimTrailingSpace(ln *styledLine, measure func(string) int) {
	for len(ln.segments) > 0 {
		last := &ln.segments[len(ln.segments)-1]
		trimmed := strings.TrimRight(last.text, " ")
		if trimmed == last.text {
			return
		}
		if trimmed == "" {
			ln.segments = ln.segments[:len(ln.segments)-1]
		} else {
			last.text = trimmed
		}
		ln.width = measureLine(ln.segments, measure)
	}
}

func measureLine(segs []styledSeg, measure func(string) int) int {
	var sb strings.Builder
	for _, s := range segs {
		sb.WriteString(s.text)
	}
	return measure(sb.String())
}

// drawToast renders a green check mark and the confirmation text, faded by [0,1].
func (o *Overlay) drawToast(w, h int, text string, fade float64) {
	ok := colOK
	ok.A = uint8(float64(ok.A) * fade)
	tx := colText
	tx.A = uint8(float64(tx.A) * fade)
	if o.face == nil {
		fillCircle(o.img, w/2, h/2, 8, ok)
		return
	}
	m := o.face.Metrics()
	baseY := (h-m.Height.Ceil())/2 + m.Ascent.Ceil()
	dc := font.Drawer{
		Dst: o.img, Src: image.NewUniform(ok), Face: o.face,
		Dot: fixed.P(toastPad, baseY),
	}
	dc.DrawString("✓")
	adv := font.MeasureString(o.face, "✓  ").Round()
	dt := font.Drawer{
		Dst: o.img, Src: image.NewUniform(tx), Face: o.face,
		Dot: fixed.P(toastPad+adv, baseY),
	}
	dt.DrawString(text)
}

// drawDownload renders the model name (ellipsized to fit) and a progress bar.
func (o *Overlay) drawDownload(label string, progress float64) {
	if o.face != nil {
		pct := fmt.Sprintf("%d%%", int(clamp(progress, 0, 1)*100))
		pctW := font.MeasureString(o.face, pct).Round()
		maxLabelW := winW - 28 - pctW - 6
		text := ellipsize(o.face, "↓ "+label, maxLabelW)
		d := font.Drawer{
			Dst: o.img, Src: image.NewUniform(colText), Face: o.face,
			Dot: fixed.P(14, 19),
		}
		d.DrawString(text)

		dp := font.Drawer{
			Dst: o.img, Src: image.NewUniform(colText), Face: o.face,
			Dot: fixed.P(winW-14-pctW, 19),
		}
		dp.DrawString(pct)
	}
	const bx, by, bh = 14, 28, 9
	bw := winW - 2*bx
	fillRoundRect(o.img, bx, by, bw, bh, 4, colVUoff)
	if fw := int(float64(bw) * clamp(progress, 0, 1)); fw > 0 {
		fillRoundRect(o.img, bx, by, fw, bh, 4, colProc)
	}
}

func ellipsize(face font.Face, s string, maxW int) string {
	if maxW <= 0 || font.MeasureString(face, s).Ceil() <= maxW {
		return s
	}
	rs := []rune(s)
	for len(rs) > 1 && font.MeasureString(face, string(rs)+"…").Ceil() > maxW {
		rs = rs[:len(rs)-1]
	}
	return string(rs) + "…"
}

// prepareBuf converts o.img (NRGBA) into premultiplied BGRA in o.buf.
func (o *Overlay) prepareBuf() {
	src := o.img.Pix
	for i := 0; i < len(src); i += 4 {
		r, g, b, a := uint32(src[i]), uint32(src[i+1]), uint32(src[i+2]), uint32(src[i+3])
		o.buf[i+0] = byte(b * a / 255) // B
		o.buf[i+1] = byte(g * a / 255) // G
		o.buf[i+2] = byte(r * a / 255) // R
		o.buf[i+3] = byte(a)           // A
	}
}

// flushPrepared sends o.buf to the X11 window in horizontal strips. xgb's
// xproto.PutImage encodes request length in a uint16 (max 256 KiB without
// BIG-REQUESTS), so splitting prevents wire-length overflow on wide cards.
func (o *Overlay) flushPrepared() {
	w, h := o.img.Rect.Dx(), o.img.Rect.Dy()
	stride := w * 4
	capBytes := o.maxPutBytes
	if capBytes <= 0 {
		capBytes = maxPutImageBytes
	}
	for _, st := range putImageStrips(w, h, capBytes) {
		data := o.buf[st.y*stride : (st.y+st.h)*stride]
		xproto.PutImage(o.conn, xproto.ImageFormatZPixmap, xproto.Drawable(o.win), o.gc,
			uint16(w), uint16(st.h), 0, int16(st.y), 0, o.depth, data)
	}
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

// --- drawing primitives with edge antialiasing ---

func blend(img *image.NRGBA, x, y int, c color.NRGBA, cov float64) {
	if x < 0 || y < 0 || x >= img.Rect.Dx() || y >= img.Rect.Dy() || cov <= 0 {
		return
	}
	i := img.PixOffset(x, y)
	sa := float64(c.A) / 255 * cov
	da := float64(img.Pix[i+3]) / 255
	outA := sa + da*(1-sa)
	if outA <= 0 {
		return
	}
	mix := func(s, d float64) byte {
		return byte((s*sa + d*da*(1-sa)) / outA)
	}
	img.Pix[i+0] = mix(float64(c.R), float64(img.Pix[i+0]))
	img.Pix[i+1] = mix(float64(c.G), float64(img.Pix[i+1]))
	img.Pix[i+2] = mix(float64(c.B), float64(img.Pix[i+2]))
	img.Pix[i+3] = byte(outA * 255)
}

func fillRect(img *image.NRGBA, x, y, w, h int, c color.NRGBA) {
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			blend(img, i, j, c, 1)
		}
	}
}

// fillRoundRect draws a rectangle with rounded corners (AA along the arcs).
func fillRoundRect(img *image.NRGBA, x, y, w, h int, r float64, c color.NRGBA) {
	if r < 0.5 {
		fillRect(img, x, y, w, h, c)
		return
	}
	fx, fy, fw, fh := float64(x), float64(y), float64(w), float64(h)
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			px, py := float64(i)+0.5, float64(j)+0.5
			cov := 1.0
			// nearest corner-arc center
			var cx, cy float64
			corner := false
			switch {
			case px < fx+r && py < fy+r:
				cx, cy, corner = fx+r, fy+r, true
			case px > fx+fw-r && py < fy+r:
				cx, cy, corner = fx+fw-r, fy+r, true
			case px < fx+r && py > fy+fh-r:
				cx, cy, corner = fx+r, fy+fh-r, true
			case px > fx+fw-r && py > fy+fh-r:
				cx, cy, corner = fx+fw-r, fy+fh-r, true
			}
			if corner {
				d := math.Hypot(px-cx, py-cy)
				cov = clamp(r-d+0.5, 0, 1)
			}
			blend(img, i, j, c, cov)
		}
	}
}

// fillCircle draws a filled circle (AA along the edge).
func fillCircle(img *image.NRGBA, cx, cy int, r float64, c color.NRGBA) {
	x0, y0 := cx-int(r)-1, cy-int(r)-1
	x1, y1 := cx+int(r)+1, cy+int(r)+1
	fcx, fcy := float64(cx), float64(cy)
	for j := y0; j <= y1; j++ {
		for i := x0; i <= x1; i++ {
			d := math.Hypot(float64(i)+0.5-fcx, float64(j)+0.5-fcy)
			blend(img, i, j, c, clamp(r-d+0.5, 0, 1))
		}
	}
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
