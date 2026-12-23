// Package tray renders a system-tray icon via StatusNotifier (DBus/SNI).
// The circle color reflects the daemon state; the menu toggles dictation on/off
// and lists recent dictations (click one to paste it).
package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"strings"
	"sync"

	"fyne.io/systray"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// State is the visual state shown by the icon.
type State int

const (
	StateDisabled State = iota
	StateIdle
	StateRecording
	StateProcessing
	StatePostProcessing
)

var (
	colDisabled = color.NRGBA{90, 90, 95, 160} // dimmed — dictation off
	colIdle     = color.NRGBA{120, 130, 150, 255}
	colRec      = color.NRGBA{229, 57, 53, 255}  // red — recording
	colProc     = color.NRGBA{255, 179, 0, 255}  // amber — transcribing
	colPost     = color.NRGBA{33, 150, 243, 255} // blue — post-processing hook running

	badgeFontPaths = []string{
		"/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/TTF/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/dejavu-sans-fonts/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Bold.ttf",
		"/usr/share/fonts/liberation-sans/LiberationSans-Bold.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Bold.ttf",
		"/usr/share/fonts/noto/NotoSans-Bold.ttf",
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/TTF/DejaVuSans.ttf",
	}
)

type iconSet struct {
	disabled, idle, rec, proc, post []byte
}

func (is iconSet) forState(s State) []byte {
	switch s {
	case StateDisabled:
		return is.disabled
	case StateRecording:
		return is.rec
	case StateProcessing:
		return is.proc
	case StatePostProcessing:
		return is.post
	default:
		return is.idle
	}
}

// Tray manages the tray icon and its menu.
type Tray struct {
	iconsW, iconsG iconSet // pre-rendered circles with lowercase 'w' (Whisper) and 'g' (GigaAM)
	tooltip        string  // base tooltip, restored after transient messages
	mToggle        *systray.MenuItem
	mAutoPaste     *systray.MenuItem // "Auto-paste" checkbox; nil if not applicable
	mPostProcess   *systray.MenuItem // "Post-process" checkbox; nil if not applicable
	mEnglishInput  *systray.MenuItem // "English input" checkbox; always shown
	mMerge         *systray.MenuItem // "Merge dictations" checkbox; nil if not applicable
	mStreaming     *systray.MenuItem // "Streaming (GigaAM)" checkbox; nil if audiocpp is not configured

	onHistory func(idx int) // invoked with the index of a clicked history entry

	mu          sync.Mutex
	curState    State
	streaming   bool                // true = GigaAM ('g'), false = Whisper ('w')
	hist        []*systray.MenuItem // history pool (newest first); nil until ready
	pendingHist []string            // history set before the menu was built
}

// Run starts the tray icon in a goroutine. onToggle toggles dictation; onQuit
// runs on "Quit"; onTap runs on a left-click of the icon (start/stop recording);
// onHistory(idx) runs when the user clicks recent-dictation idx. historySize is
// the number of history slots in the menu. onAutoPaste, if non-nil, adds an
// "Auto-paste" checkbox (initial state autoPasteOn) that runs it on each click;
// pass nil to omit the item (e.g. the non-paste injector). onPostProcess, if
// non-nil, adds a "Post-process" checkbox (initial state postProcessOn) that runs
// it on each click; pass nil to omit the item (e.g. no post-process script
// configured). onEnglishInput adds an "English input" checkbox (initial state
// englishInputOn) that runs it on each click; pass nil to omit. onMerge adds a
// "Merge dictations" checkbox (initial state mergeOn) the same way. onStreaming,
// if non-nil, adds a "Streaming (GigaAM)" checkbox (initial state streamingOn)
// that switches between GigaAM streaming ('g' badge) and Whisper offline ('w'
// badge). version is the build version, shown as a disabled menu title and in
// the tooltip. The returned Tray can be updated immediately, before the tray
// host is ready.
func Run(onToggle, onQuit, onTap func(), onHistory func(idx int), historySize int, onAutoPaste func(), autoPasteOn bool, onPostProcess func(), postProcessOn bool, onEnglishInput func(), englishInputOn bool, onMerge func(), mergeOn bool, onStreaming func(), streamingOn bool, version string) *Tray {
	face := loadBadgeFont()
	t := &Tray{
		iconsW:    buildIconSet(face, 'w'),
		iconsG:    buildIconSet(face, 'g'),
		curState:  StateIdle,
		streaming: streamingOn,
		tooltip:   "vole " + version + " — voice dictation",
		onHistory: onHistory,
	}
	if historySize < 0 {
		historySize = 0
	}
	// Wire the left-click handler before the item registers; this also makes the
	// menu open on right-click (ItemIsMenu becomes false) consistently across hosts.
	if onTap != nil {
		systray.SetOnTapped(onTap)
	}
	ready := func() {
		systray.SetTitle("vole")
		systray.SetTooltip(t.tooltip)
		t.applyIcon()

		// version title, greyed (like the recent-dictations header below)
		mVersion := systray.AddMenuItem("vole "+version, "")
		mVersion.Disable()
		systray.AddSeparator()

		// controls first, set off by a separator, so they stay reachable above a
		// long history list
		mToggle := systray.AddMenuItem("Disable dictation", "Pause/resume push-to-talk")
		var (
			mAutoPaste    *systray.MenuItem
			autoPasteCh   <-chan struct{}
			mPostProcess  *systray.MenuItem
			postProcessCh <-chan struct{}
			mEnglishInput *systray.MenuItem
			englishInCh   <-chan struct{}
			mMerge        *systray.MenuItem
			mergeCh       <-chan struct{}
			mStreaming    *systray.MenuItem
			streamingCh   <-chan struct{}
		)
		if onAutoPaste != nil {
			mAutoPaste = systray.AddMenuItemCheckbox("Auto-paste",
				"Paste after dictation (off: only copy to the clipboard)", autoPasteOn)
			autoPasteCh = mAutoPaste.ClickedCh
		}
		if onPostProcess != nil {
			mPostProcess = systray.AddMenuItemCheckbox("Post-process",
				"Run a script on each dictation to clean up the transcript", postProcessOn)
			postProcessCh = mPostProcess.ClickedCh
		}
		if onEnglishInput != nil {
			mEnglishInput = systray.AddMenuItemCheckbox("English input",
				"Shift-combo: transcribe English speech (off: translate Russian→English)", englishInputOn)
			englishInCh = mEnglishInput.ClickedCh
		}
		if onMerge != nil {
			mMerge = systray.AddMenuItemCheckbox("Merge dictations",
				"Dictating again before the text lands continues it instead of starting a new one", mergeOn)
			mergeCh = mMerge.ClickedCh
		}
		t.mu.Lock()
		curStreaming := t.streaming
		t.mu.Unlock()
		if onStreaming != nil {
			mStreaming = systray.AddMenuItemCheckbox("Streaming (GigaAM)",
				"On: streaming GigaAM-v4 (CPU, live overlay). Off: offline Whisper (GPU)", curStreaming)
			streamingCh = mStreaming.ClickedCh
		}
		mQuit := systray.AddMenuItem("Quit", "Stop vole")

		t.mu.Lock()
		t.mToggle = mToggle
		t.mAutoPaste = mAutoPaste
		t.mPostProcess = mPostProcess
		t.mEnglishInput = mEnglishInput
		t.mMerge = mMerge
		t.mStreaming = mStreaming
		// Re-sync in case SetStreaming ran between reading curStreaming and publishing mStreaming.
		if t.mStreaming != nil {
			if t.streaming {
				t.mStreaming.Check()
			} else {
				t.mStreaming.Uncheck()
			}
		}
		t.mu.Unlock()

		go func() {
			for {
				select {
				case <-mToggle.ClickedCh:
					onToggle()
				case <-autoPasteCh: // nil when omitted: this case never fires
					if onAutoPaste != nil {
						onAutoPaste()
					}
				case <-postProcessCh: // nil when omitted: this case never fires
					if onPostProcess != nil {
						onPostProcess()
					}
				case <-englishInCh: // nil when omitted: this case never fires
					if onEnglishInput != nil {
						onEnglishInput()
					}
				case <-mergeCh: // nil when omitted: this case never fires
					if onMerge != nil {
						onMerge()
					}
				case <-streamingCh: // nil when omitted: this case never fires
					if onStreaming != nil {
						onStreaming()
					}
				case <-mQuit.ClickedCh:
					systray.Quit()
					return
				}
			}
		}()
		systray.AddSeparator()

		// recent dictations (header + a hidden pool, newest first)
		header := systray.AddMenuItem("Recent dictations", "")
		header.Disable()
		hist := make([]*systray.MenuItem, historySize)
		for i := range hist {
			it := systray.AddMenuItem("", "")
			it.Hide()
			hist[i] = it
			go func(idx int, ch <-chan struct{}) {
				for range ch {
					if t.onHistory != nil {
						t.onHistory(idx)
					}
				}
			}(i, it.ClickedCh)
		}

		t.mu.Lock()
		t.hist = hist
		pending := t.pendingHist
		t.pendingHist = nil
		t.mu.Unlock()
		if pending != nil {
			t.SetHistory(pending)
		}
	}
	go systray.Run(ready, onQuit)
	return t
}

// SetHistory updates the recent-dictations menu (texts newest first). The label
// is a one-line truncation; the full text is the tooltip. Safe to call before
// the menu is built (applied once it is).
func (t *Tray) SetHistory(texts []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hist == nil {
		t.pendingHist = texts
		return
	}
	for i, it := range t.hist {
		if i < len(texts) {
			it.SetTitle(histLabel(texts[i]))
			it.SetTooltip(texts[i])
			it.Show()
		} else {
			it.Hide()
		}
	}
}

// histLabel collapses whitespace and truncates text to a one-line menu label.
func histLabel(text string) string {
	s := strings.Join(strings.Fields(text), " ")
	const max = 50
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

// SetEnabled reflects the enabled/disabled state in the icon and menu label.
func (t *Tray) SetEnabled(enabled bool) {
	t.mu.Lock()
	if t.mToggle != nil {
		if enabled {
			t.mToggle.SetTitle("Disable dictation")
		} else {
			t.mToggle.SetTitle("Enable dictation")
		}
	}
	if enabled {
		t.curState = StateIdle
	} else {
		t.curState = StateDisabled
	}
	t.applyIconLocked()
	t.mu.Unlock()
}

// SetAutoPaste reflects the auto-paste toggle state in the menu checkbox.
func (t *Tray) SetAutoPaste(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mAutoPaste == nil {
		return
	}
	if on {
		t.mAutoPaste.Check()
	} else {
		t.mAutoPaste.Uncheck()
	}
}

// SetPostProcess reflects the post-process toggle state in the menu checkbox.
func (t *Tray) SetPostProcess(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mPostProcess == nil {
		return
	}
	if on {
		t.mPostProcess.Check()
	} else {
		t.mPostProcess.Uncheck()
	}
}

// SetEnglishInput reflects the English-input toggle state in the menu checkbox.
func (t *Tray) SetEnglishInput(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mEnglishInput == nil {
		return
	}
	if on {
		t.mEnglishInput.Check()
	} else {
		t.mEnglishInput.Uncheck()
	}
}

// SetMerge reflects the merge-dictations toggle state in the menu checkbox.
func (t *Tray) SetMerge(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mMerge == nil {
		return
	}
	if on {
		t.mMerge.Check()
	} else {
		t.mMerge.Uncheck()
	}
}

// SetStreaming reflects the active ASR engine in both the menu checkbox and
// the tray icon badge ('g' for GigaAM streaming, 'w' for Whisper offline).
func (t *Tray) SetStreaming(on bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.streaming = on
	if t.mStreaming != nil {
		if on {
			t.mStreaming.Check()
		} else {
			t.mStreaming.Uncheck()
		}
	}
	t.applyIconLocked()
}

// SetTooltip updates the tray tooltip (e.g. download progress).
func (t *Tray) SetTooltip(s string) {
	systray.SetTooltip(s)
}

// ResetTooltip restores the base tooltip (after a transient message).
func (t *Tray) ResetTooltip() {
	systray.SetTooltip(t.tooltip)
}

// SetState updates the icon for the current dictation phase, preserving the
// active engine badge ('w' / 'g').
func (t *Tray) SetState(s State) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.curState = s
	t.applyIconLocked()
}

func (t *Tray) applyIcon() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.applyIconLocked()
}

// applyIconLocked serializes systray.SetIcon under t.mu so out-of-order calls
// cannot overwrite a newer state color or w/g badge.
func (t *Tray) applyIconLocked() {
	if t.streaming {
		systray.SetIcon(t.iconsG.forState(t.curState))
	} else {
		systray.SetIcon(t.iconsW.forState(t.curState))
	}
}

func buildIconSet(face font.Face, badge rune) iconSet {
	return iconSet{
		disabled: pngCircle(colDisabled, face, badge),
		idle:     pngCircle(colIdle, face, badge),
		rec:      pngCircle(colRec, face, badge),
		proc:     pngCircle(colProc, face, badge),
		post:     pngCircle(colPost, face, badge),
	}
}

func loadBadgeFont() font.Face {
	for _, p := range badgeFontPaths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		ft, err := opentype.Parse(b)
		if err != nil {
			continue
		}
		face, err := opentype.NewFace(ft, &opentype.FaceOptions{
			Size: 30, DPI: 96, Hinting: font.HintingFull,
		})
		if err == nil {
			return face
		}
	}
	return nil
}

// pngCircle draws a filled antialiased circle of the given color (PNG, alpha)
// with an optional centered lowercase mode badge ('w' / 'g') inside.
func pngCircle(c color.NRGBA, face font.Face, badge rune) []byte {
	const s = 64
	img := image.NewNRGBA(image.Rect(0, 0, s, s))
	cx, cy, r := float64(s)/2, float64(s)/2, float64(s)*0.44
	for y := 0; y < s; y++ {
		for x := 0; x < s; x++ {
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			cov := r - d + 0.7
			if cov <= 0 {
				continue
			}
			if cov > 1 {
				cov = 1
			}
			img.SetNRGBA(x, y, color.NRGBA{c.R, c.G, c.B, uint8(float64(c.A) * cov)})
		}
	}
	if face != nil && badge != 0 {
		// Pick a high-contrast glyph color against the circle luminance (dark
		// on bright amber, crisp white on slate/red/blue).
		lum := 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
		fg := color.NRGBA{255, 255, 255, 255}
		if c.A < 200 {
			fg = color.NRGBA{235, 235, 240, 215}
		} else if lum > 155 {
			fg = color.NRGBA{24, 24, 37, 255}
		}
		glyph := string(badge)
		b, _ := font.BoundString(face, glyph)
		gw := (b.Max.X - b.Min.X).Round()
		gh := (b.Max.Y - b.Min.Y).Round()
		dx := (s-gw)/2 - b.Min.X.Round()
		dy := (s-gh)/2 - b.Min.Y.Round()
		d := font.Drawer{
			Dst:  img,
			Src:  image.NewUniform(fg),
			Face: face,
			Dot:  fixed.P(dx, dy),
		}
		d.DrawString(glyph)
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
