// Package overlay is a floating indicator centered near the top of the screen:
// a rounded translucent panel with a status icon, a VU meter (or an animated
// ellipsis during transcribing/post-processing), a language label, and an
// optional live transcript card below it. After a tray-click dictation it also
// shows a brief, fading "copied to clipboard" toast in the same place.
//
// Rendering goes into an image.NRGBA converted to premultiplied BGRA and is
// presented through a backend surface (X11 override-redirect window or Wayland
// zwlr_layer_shell_v1 surface). All surface calls run on the loop goroutine.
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
	cardGap        = 6   // transparent vertical gap between the pill and the card
	cardPadX       = 14  // horizontal padding inside the transcript card
	cardPadY       = 9   // vertical padding inside the transcript card
	cardMinW       = 260 // minimum card width once text appears
	defaultMaxW    = 640 // default maximum card width (clamped to monitorW - 80)
	defaultMaxLine = 3   // default maximum visible lines in the transcript card
	monitorMargin  = 80  // keep at least this much horizontal margin on the monitor

	// Activity dots shown in place of the VU meter during processing and
	// post-processing.
	activityDotCount   = 3
	activityDotSpacing = 16
	activityCycleSec   = 1.05
	activityStagger    = 0.18
	activityPulseSpan  = 0.55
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
	colDotIdle = color.NRGBA{82, 86, 112, 255}  // resting dot color during activity animation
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

// surface abstracts the display window backing an Overlay (X11 override-redirect
// window or Wayland zwlr_layer_shell_v1 surface). All methods are invoked
// exclusively from Overlay's loop goroutine.
type surface interface {
	// Show maps the surface at size (w, h) and returns the active monitor width
	// in logical pixels (<=0 if unknown).
	Show(w, h int) (monW int, err error)
	// MonitorWidth returns the latest known width of the output showing the
	// surface (<=0 if unknown).
	MonitorWidth() int
	// Present blits premultiplied BGRA pixels of size (w, h) onto the mapped
	// surface. When resized is true, the surface is resized (keeping its
	// top-center anchor) before or atomically with displaying the frame.
	Present(bgra []byte, w, h int, resized bool) error
	// Hide unmaps the surface and releases per-show display resources.
	Hide()
	// Close destroys all display resources and closes the display connection.
	Close()
}

// Overlay is the managed indicator. Created with New, NewWithOptions, or
// NewWayland, and released with Close.
type Overlay struct {
	surf      surface
	face      font.Face
	faceSmall font.Face

	showTranscript bool
	maxCardW       int
	maxLines       int

	// Owned exclusively by loop goroutine.
	img          *image.NRGBA
	buf          []byte
	mapped       bool
	monW         int
	peakW, peakH int // monotonic high-water size for the current dictation
	curLines     []styledLine
	presentErr   bool // suppress repeated Present error logs

	mu        sync.Mutex
	visGen    uint64 // monotonic visibility generation; guards posted Show/Hide/Toast closures
	mode      Mode
	modeAt    time.Time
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

func newOverlay(surf surface, opts Options) *Overlay {
	maxW := opts.MaxWidth
	if maxW <= 0 {
		maxW = defaultMaxW
	}
	maxLn := opts.MaxLines
	if maxLn <= 0 {
		maxLn = defaultMaxLine
	}
	o := &Overlay{
		surf:           surf,
		monW:           surf.MonitorWidth(),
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
	return o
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
		o.surf.Close()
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
				o.visGen++
			}
			o.mu.Unlock()
			switch {
			case expired:
				o.mapped = false
				o.peakW, o.peakH = 0, 0
				o.curLines = nil
				o.surf.Hide()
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
	o.visGen++
	gen := o.visGen
	o.mode = ModeRecording
	o.modeAt = time.Now()
	o.lang = lang
	o.level = 0
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		if o.visGen != gen {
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
// Non-blocking: the loop goroutine re-lays out and resizes the surface on its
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
	o.visGen++
	gen := o.visGen
	o.mode = ModeDownloading
	o.modeAt = time.Now()
	o.label = label
	o.progress = 0
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		active := o.visGen == gen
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

// SetMode switches the mode (for example, to transcribing or post-processing).
func (o *Overlay) SetMode(m Mode) {
	o.mu.Lock()
	if o.mode != m {
		o.mode = m
		o.modeAt = time.Now()
	}
	o.mu.Unlock()
}

// Toast shows a brief, fading "copied to clipboard" confirmation centered-top.
// It dismisses itself after toastDur (see loop).
func (o *Overlay) Toast(text string) {
	now := time.Now()
	o.mu.Lock()
	o.visGen++
	gen := o.visGen
	o.mode = ModeToast
	o.modeAt = now
	o.toastText = text
	o.toastAt = now
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		active := o.visGen == gen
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
	o.visGen++
	gen := o.visGen
	o.mode = ModeHidden
	o.confirmed = ""
	o.pending = ""
	o.txDirty = false
	o.mu.Unlock()
	o.post(func() {
		o.mu.Lock()
		active := o.visGen == gen
		o.mu.Unlock()
		if !active {
			return
		}
		o.mapped = false
		o.peakW, o.peakH = 0, 0
		o.curLines = nil
		o.surf.Hide()
	})
}

// Close shuts down the loop goroutine (which destroys the surface and closes
// the display connection on its own thread) and waits until cleanup finishes.
func (o *Overlay) Close() {
	o.closeOnce.Do(func() {
		close(o.quit)
		<-o.done
	})
}

// show resizes the backing image, maps the surface at w×h, and draws the
// current state. Runs on the loop goroutine.
func (o *Overlay) show(w, h int) {
	o.resizeBuf(w, h)
	monW, err := o.surf.Show(w, h)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[vole] overlay show:", err)
		o.mapped = false
		return
	}
	if monW > 0 {
		o.monW = monW
	}
	o.presentErr = false
	o.mapped = true
	o.draw()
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
	mode, modeAt, lang, level, progress, label := o.mode, o.modeAt, o.lang, o.level, o.progress, o.label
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

	resized := resizeTarget[0] > 0 && resizeTarget[1] > 0
	if resized {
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
		o.drawRecording(pillX, lang, level, mode, time.Since(modeAt))
		if len(o.curLines) > 0 && h > winH+cardGap {
			cardY := winH + cardGap
			cardH := h - cardY
			fillRoundRect(o.img, 0, cardY, w, cardH, radius, colBG)
			o.drawTranscript(cardY, cardH)
		}
	}

	// Render + premultiply before presenting so resize and blit happen cleanly.
	o.prepareBuf()
	if err := o.surf.Present(o.buf, w, h, resized); err != nil {
		if !o.presentErr {
			fmt.Fprintln(os.Stderr, "[vole] overlay present:", err)
			o.presentErr = true
		}
	} else {
		o.presentErr = false
	}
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

	if mw := o.surf.MonitorWidth(); mw > 0 {
		o.monW = mw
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

// drawRecording renders the status icon, either the live VU meter (recording)
// or an animated 3-dot ellipsis (processing/post-processing), and the language
// label inside the indicator pill starting at pillX.
func (o *Overlay) drawRecording(pillX int, lang string, level float64, mode Mode, elapsed time.Duration) {
	// status icon on the left
	icon := colRec
	iconR := 7.5
	switch mode {
	case ModeProcessing:
		icon = colProc
		iconR = 7.1 + 0.5*math.Sin(elapsed.Seconds()*4.0)
	case ModePostProcessing:
		icon = colPost
		iconR = 7.1 + 0.5*math.Sin(elapsed.Seconds()*4.0)
	}
	fillCircleF(o.img, float64(pillX+25), float64(winH)/2, iconR, icon)

	if mode == ModeProcessing || mode == ModePostProcessing {
		// Animated 3-dot ellipsis centered in the middle slot (x = 42..136).
		const centerX = 89.0
		const centerY = float64(winH) / 2
		startX := centerX - float64(activityDotCount-1)*activityDotSpacing/2
		for i := 0; i < activityDotCount; i++ {
			dy, r, intensity := activityDotState(elapsed, i)
			c := lerpColor(colDotIdle, icon, intensity)
			fillCircleF(o.img, float64(pillX)+startX+float64(i*activityDotSpacing), centerY+dy, r, c)
		}
	} else {
		// Live VU meter during recording.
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

// activityDotState returns the vertical offset (px), radius (px), and color
// blend intensity [0,1] for dot idx in the processing/post-processing ellipsis.
func activityDotState(elapsed time.Duration, idx int) (dy, r, intensity float64) {
	if elapsed < 0 {
		elapsed = 0
	}
	u := math.Mod(elapsed.Seconds()/activityCycleSec-float64(idx)*activityStagger, 1.0)
	if u < 0 {
		u += 1.0
	}
	var pulse float64
	if u < activityPulseSpan {
		pulse = math.Sin(math.Pi * u / activityPulseSpan)
	}
	return -2.5 * pulse, 3.1 + 1.3*pulse, pulse
}

func lerpColor(a, b color.NRGBA, t float64) color.NRGBA {
	t = clamp(t, 0, 1)
	mix := func(x, y uint8) uint8 {
		return uint8(math.Round(float64(x) + (float64(y)-float64(x))*t))
	}
	return color.NRGBA{
		R: mix(a.R, b.R),
		G: mix(a.G, b.G),
		B: mix(a.B, b.B),
		A: mix(a.A, b.A),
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
// Both X11 32-bit ZPixmap and Wayland WL_SHM_FORMAT_ARGB8888 (little-endian)
// expect premultiplied BGRA bytes.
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

// fillCircle draws a filled circle (AA along the edge) at integer coordinates.
func fillCircle(img *image.NRGBA, cx, cy int, r float64, c color.NRGBA) {
	fillCircleF(img, float64(cx), float64(cy), r, c)
}

// fillCircleF draws a filled circle (AA along the edge) at sub-pixel coordinates.
func fillCircleF(img *image.NRGBA, fcx, fcy, r float64, c color.NRGBA) {
	x0, y0 := int(math.Floor(fcx-r))-1, int(math.Floor(fcy-r))-1
	x1, y1 := int(math.Ceil(fcx+r))+1, int(math.Ceil(fcy+r))+1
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
