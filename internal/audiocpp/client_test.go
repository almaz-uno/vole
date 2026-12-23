package audiocpp

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/almaz-uno/vole/internal/asr"
	"github.com/almaz-uno/vole/internal/audio"
)

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		in       string
		wantBase string
		wantSock string
		wantErr  bool
	}{
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080", "", false},
		{"https://asr.local:8443", "https://asr.local:8443", "", false},
		{"unix:/run/user/1000/audiocpp.sock", "http://localhost", "/run/user/1000/audiocpp.sock", false},
		{"unix:///tmp/test.sock", "http://localhost", "/tmp/test.sock", false},
		{"http://", "", "", true},
		{"ftp://bad", "", "", true},
		{"unix:", "", "", true},
	}
	for _, tc := range cases {
		base, sock, err := parseEndpoint(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("parseEndpoint(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if base != tc.wantBase || sock != tc.wantSock {
			t.Fatalf("parseEndpoint(%q) = (%q, %q), want (%q, %q)", tc.in, base, sock, tc.wantBase, tc.wantSock)
		}
	}
}

// TestStreamFullDuplexSSE verifies that incremental SSE deltas arrive BEFORE
// CloseAudio() sends EOF, and that the final transcript matches transcript.text.done.
func TestStreamFullDuplexSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/audio/transcriptions/live":
			if got := r.URL.Query().Get("sample_format"); got != "s16le" {
				t.Errorf("sample_format = %q, want s16le", got)
			}
			fl, ok := w.(http.Flusher)
			if !ok {
				t.Fatal("ResponseWriter does not implement Flusher")
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fl.Flush()

			// Read first PCM chunk, immediately emit a live delta before EOF.
			buf := make([]byte, 4096)
			if _, err := io.ReadAtLeast(r.Body, buf, 16); err != nil {
				t.Errorf("read first chunk: %v", err)
				return
			}
			fmt.Fprint(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"Привет\"}\n\n")
			fl.Flush()

			// Wait for the client to close audio (EOF), then emit tail + done.
			_, _ = io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\", мир!\"}\n\n")
			fmt.Fprint(w, "data: {\"type\":\"transcript.text.done\",\"text\":\"Привет, мир!\"}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng, err := New(Config{URL: srv.URL, Model: "gigaam-v4"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	select {
	case <-eng.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("engine did not become ready")
	}

	st, err := eng.StartStream(context.Background(), asr.StreamOpts{})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	defer st.Cancel()

	if err := st.WritePCM(make([]byte, 64)); err != nil {
		t.Fatalf("WritePCM: %v", err)
	}

	// Verify the first delta arrives while audio is still open (full-duplex).
	select {
	case ev := <-st.Events():
		if ev.Confirmed != "Привет" || ev.Final {
			t.Fatalf("unexpected first event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live delta before CloseAudio")
	}

	if err := st.CloseAudio(); err != nil {
		t.Fatalf("CloseAudio: %v", err)
	}

	got, err := st.Result()
	if err != nil {
		t.Fatalf("Result: %v", err)
	}
	if got != "Привет, мир!" {
		t.Fatalf("final text = %q, want %q", got, "Привет, мир!")
	}
}

// TestLiveManagedServer exercises the full managed subprocess + unix socket +
// live full-duplex SSE flow against a real audiocpp_server binary when
// AUDIOCPP_TEST_BIN, AUDIOCPP_TEST_MODEL, and AUDIOCPP_TEST_WAV are set.
func TestLiveManagedServer(t *testing.T) {
	bin := os.Getenv("AUDIOCPP_TEST_BIN")
	model := os.Getenv("AUDIOCPP_TEST_MODEL")
	wavPath := os.Getenv("AUDIOCPP_TEST_WAV")
	if bin == "" || model == "" || wavPath == "" {
		t.Skip("set AUDIOCPP_TEST_BIN, AUDIOCPP_TEST_MODEL, and AUDIOCPP_TEST_WAV to run live test")
	}

	samples, err := audio.ReadWAV16(wavPath)
	if err != nil {
		t.Fatalf("ReadWAV16: %v", err)
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		v := int16(s * 32767)
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}

	sock := filepath.Join(t.TempDir(), "audiocpp.sock")
	eng, err := New(Config{
		URL:             "unix:" + sock,
		Model:           "gigaam-v4",
		FutureContextMs: 320,
		Head:            "e2e",
		ServerBin:       bin,
		ModelPath:       model,
		Backend:         "cpu",
		Threads:         6,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	select {
	case <-eng.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("managed audiocpp_server did not become ready")
	}

	st, err := eng.StartStream(context.Background(), asr.StreamOpts{})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	defer st.Cancel()

	// Collect live events concurrently while feeding PCM in 128 ms chunks.
	var liveCount int
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range st.Events() {
			if !ev.Final && ev.Confirmed != "" {
				liveCount++
			}
		}
	}()

	const chunkBytes = 4096 // 128 ms @ 16 kHz s16le
	for off := 0; off < len(pcm); off += chunkBytes {
		end := off + chunkBytes
		if end > len(pcm) {
			end = len(pcm)
		}
		if err := st.WritePCM(pcm[off:end]); err != nil {
			t.Fatalf("WritePCM: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	tEOF := time.Now()
	if err := st.CloseAudio(); err != nil {
		t.Fatalf("CloseAudio: %v", err)
	}

	text, err := st.Result()
	flushDur := time.Since(tEOF)
	<-evDone
	if err != nil {
		t.Fatalf("Result: %v", err)
	}
	t.Logf("live events=%d, tail flush=%s, text=%q", liveCount, flushDur, text)
	if liveCount == 0 {
		t.Fatal("expected incremental live events before completion")
	}
	if strings.TrimSpace(text) == "" {
		t.Fatal("expected non-empty transcript")
	}
	if expect := os.Getenv("AUDIOCPP_TEST_EXPECT"); expect != "" && !strings.Contains(text, expect) {
		t.Fatalf("transcript %q missing expected substring %q", text, expect)
	}
}

// TestStreamOverflowEventsDoesNotDeadlock verifies that readLoop and Result do
// not deadlock when the caller never drains Events() even after >16 deltas.
func TestStreamOverflowEventsDoesNotDeadlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		fl := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fl.Flush()
		_, _ = io.Copy(io.Discard, r.Body)
		for i := 0; i < 30; i++ {
			fmt.Fprintf(w, "data: {\"type\":\"transcript.text.delta\",\"delta\":\"w%d \"}\n\n", i)
		}
		fmt.Fprint(w, "data: {\"type\":\"transcript.text.done\",\"text\":\"final ok\"}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	eng, err := New(Config{URL: srv.URL, Model: "gigaam-v4"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()
	if err := eng.WaitReady(context.Background()); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	st, err := eng.StartStream(context.Background(), asr.StreamOpts{})
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	defer st.Cancel()
	_ = st.WritePCM(make([]byte, 64))
	_ = st.CloseAudio()

	done := make(chan struct{})
	var got string
	var rerr error
	go func() {
		got, rerr = st.Result()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Result deadlocked when Events() was not drained")
	}
	if rerr != nil || got != "final ok" {
		t.Fatalf("Result = (%q, %v), want (\"final ok\", nil)", got, rerr)
	}
}
