package overlay

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// monoMeasure is a deterministic 10px-per-rune metric so tests do not depend on
// host TrueType fonts.
func monoMeasure(s string) int {
	return utf8.RuneCountInString(s) * 10
}

func lineText(ln styledLine) string {
	var sb strings.Builder
	for _, seg := range ln.segments {
		sb.WriteString(seg.text)
	}
	return sb.String()
}

func TestLayoutTranscript_Empty(t *testing.T) {
	lines, w := layoutTranscriptMeasure(monoMeasure, "   ", "\n\t", 200, 3)
	if len(lines) != 0 || w != 0 {
		t.Fatalf("expected empty layout, got %d lines, width %d", len(lines), w)
	}
}

func TestLayoutTranscript_SingleLineConfirmedAndPending(t *testing.T) {
	lines, w := layoutTranscriptMeasure(monoMeasure, "привет мир", " тест", 300, 3)
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d", len(lines))
	}
	if got := lineText(lines[0]); got != "привет мир тест" {
		t.Fatalf("unexpected text: %q", got)
	}
	if w != 150 {
		t.Fatalf("expected width 150, got %d", w)
	}
	if len(lines[0].segments) != 2 || lines[0].segments[0].pending || !lines[0].segments[1].pending {
		t.Fatalf("unexpected segments: %+v", lines[0].segments)
	}
}

func TestLayoutTranscript_WrapsAndClipsToTailWithEllipsis(t *testing.T) {
	// Each word is 4 runes (40px) + 10px space. maxTextW=100 fits two words per line.
	text := "один дваа трии четр пять шест семь восм"
	lines, w := layoutTranscriptMeasure(monoMeasure, text, "", 100, 2)
	if len(lines) != 2 {
		t.Fatalf("expected 2 clipped lines, got %d", len(lines))
	}
	if !strings.HasPrefix(lineText(lines[0]), "… ") {
		t.Fatalf("first visible line must start with ellipsis: %q", lineText(lines[0]))
	}
	if got := lineText(lines[1]); got != "семь восм" {
		t.Fatalf("last line should keep the tail: %q", got)
	}
	if w > 100 {
		t.Fatalf("width %d exceeded maxTextW 100", w)
	}
}

func TestLayoutTranscript_BreaksOversizedWordByRunes(t *testing.T) {
	lines, w := layoutTranscriptMeasure(monoMeasure, "abcdefghijkl", "", 50, 3)
	if len(lines) != 3 {
		t.Fatalf("expected 3 wrapped lines, got %d", len(lines))
	}
	if got := lineText(lines[0]); got != "abcde" {
		t.Fatalf("line 0 = %q", got)
	}
	if got := lineText(lines[2]); got != "kl" {
		t.Fatalf("line 2 = %q", got)
	}
	if w > 50 {
		t.Fatalf("width %d exceeded maxTextW 50", w)
	}
}

func TestPutImageStrips_RespectsX11MaxRequestLength(t *testing.T) {
	const x11MaxReqBytes = 65535 * 4
	for _, sz := range [][2]int{{188, 46}, {640, 118}, {640, 220}, {1920, 300}} {
		w, h := sz[0], sz[1]
		strips := putImageStrips(w, h, maxPutImageBytes)
		covered := 0
		for _, st := range strips {
			if st.y != covered {
				t.Fatalf("%dx%d: gap at y=%d (expected %d)", w, h, st.y, covered)
			}
			reqBytes := 24 + w*st.h*4
			if reqBytes > x11MaxReqBytes {
				t.Fatalf("%dx%d: strip y=%d h=%d produces %d bytes > X11 uint16 limit %d",
					w, h, st.y, st.h, reqBytes, x11MaxReqBytes)
			}
			covered += st.h
		}
		if covered != h {
			t.Fatalf("%dx%d: covered %d rows, want %d", w, h, covered, h)
		}
	}
}

func TestLayoutTranscript_MidWordConfirmedPendingStaysTogether(t *testing.T) {
	// "hello " (60px) + "auto" (40px) + "mobile" (60px) = 160px; maxTextW=110 must
	// wrap the whole "automobile" onto line 2 instead of splitting "auto" / "mobile".
	lines, _ := layoutTranscriptMeasure(monoMeasure, "hello auto", "mobile", 110, 3)
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d (%+v)", len(lines), lines)
	}
	if got := lineText(lines[0]); got != "hello" {
		t.Fatalf("line 0 = %q, want %q", got, "hello")
	}
	if got := lineText(lines[1]); got != "automobile" {
		t.Fatalf("line 1 = %q, want %q", got, "automobile")
	}
	if len(lines[1].segments) != 2 || lines[1].segments[0].pending || !lines[1].segments[1].pending {
		t.Fatalf("expected styled confirmed+pending parts on line 1, got %+v", lines[1].segments)
	}
}

func TestLayoutTranscript_EllipsisNoDoubleSpace(t *testing.T) {
	lines, w := layoutTranscriptMeasure(monoMeasure, "one two three four five six", "", 80, 2)
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	if strings.HasPrefix(lineText(lines[0]), "…  ") {
		t.Fatalf("ellipsis produced double space: %q", lineText(lines[0]))
	}
	if w > 80 {
		t.Fatalf("width %d exceeded maxTextW 80", w)
	}
}
