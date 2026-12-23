// Package audiocpp implements a StreamingEngine backed by audio.cpp's
// audiocpp_server (POST /v1/audio/transcriptions/live over HTTP/1.1 chunked
// upload + Server-Sent Events on the same connection).
//
// Running inference in audiocpp_server (external systemd service or managed
// subprocess) keeps audio.cpp's ggml ABI isolated from whisper.cpp's libggml
// so both engines coexist cleanly in one vole binary with zero extra CGO deps.
package audiocpp

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/almaz-uno/vole/internal/asr"
)

// Config configures the audiocpp streaming engine.
type Config struct {
	// URL is the server endpoint: "http://127.0.0.1:8080", "unix:/path/to.sock",
	// or "unix:///path/to.sock". When empty and ServerBin is set, a runtime unix
	// socket path is chosen automatically.
	URL             string
	Model           string // registered model ID on audiocpp_server (e.g. "gigaam-v4")
	FutureContextMs int    // Zapformer lookahead: 160 | 320 | 640 (default 320)
	Head            string // Zapformer head: "e2e" (default) | "raw"

	// Optional managed subprocess configuration. When ServerBin is empty, vole
	// connects to an externally managed audiocpp_server at URL.
	ServerBin string
	ModelPath string
	Backend   string // "cpu" (default) | "vulkan"
	Threads   int    // CPU threads (default 6)
}

// Engine is a StreamingEngine talking to audiocpp_server.
type Engine struct {
	cfg        Config
	baseURL    string // normalized http://... base URL used with client
	unixSock   string // non-empty when talking over a POSIX unix socket
	client     *http.Client
	ready      chan struct{}
	readyOnce  sync.Once
	initMu     sync.Mutex
	initErr    error
	cancelInit context.CancelFunc

	proc *managedServer // nil when using an external server
}

var _ asr.StreamingEngine = (*Engine)(nil)

// New creates an audiocpp streaming engine. When cfg.ServerBin is set it spawns
// audiocpp_server as a managed subprocess; in all cases it polls /health in the
// background and closes Ready() once the server is reachable.
func New(cfg Config) (*Engine, error) {
	if cfg.Model == "" {
		cfg.Model = "gigaam-v4"
	}
	if cfg.FutureContextMs <= 0 {
		cfg.FutureContextMs = 320
	}
	if cfg.Head == "" {
		cfg.Head = "e2e"
	}
	if cfg.Backend == "" {
		cfg.Backend = "cpu"
	}
	if cfg.Threads <= 0 {
		cfg.Threads = 6
	}
	if cfg.URL == "" && cfg.ServerBin == "" {
		cfg.ServerBin = FindServerBin("")
	}
	if cfg.URL == "" {
		if cfg.ServerBin != "" {
			cfg.URL = "unix:" + defaultManagedSocket()
		} else {
			cfg.URL = "http://127.0.0.1:8080"
		}
	}

	baseURL, unixSock, err := parseEndpoint(cfg.URL)
	if err != nil {
		return nil, err
	}

	tr := &http.Transport{
		ForceAttemptHTTP2:  false, // live endpoint uses HTTP/1.1 chunked full-duplex
		DisableCompression: true,
		IdleConnTimeout:    90 * time.Second,
	}
	if unixSock != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", unixSock)
		}
	}

	initCtx, cancelInit := context.WithCancel(context.Background())
	e := &Engine{
		cfg:        cfg,
		baseURL:    baseURL,
		unixSock:   unixSock,
		client:     &http.Client{Transport: tr, Timeout: 0}, // no client-wide timeout; per-stream ctx governs lifetime
		ready:      make(chan struct{}),
		cancelInit: cancelInit,
	}

	if cfg.ServerBin != "" {
		proc, err := startManagedServer(cfg, unixSock, baseURL)
		if err != nil {
			cancelInit()
			return nil, err
		}
		e.proc = proc
	}

	go e.waitReady(initCtx)
	return e, nil
}

// Name returns a human-readable identifier for logs and notifications.
func (e *Engine) Name() string {
	return "audiocpp/" + e.cfg.Model
}

// Ready returns a channel closed once audiocpp_server responds 200 on /health
// (or startup fails / is canceled — inspect WaitReady for the error).
func (e *Engine) Ready() <-chan struct{} {
	return e.ready
}

// WaitReady blocks until audiocpp_server is ready, startup fails, or ctx is
// canceled.
func (e *Engine) WaitReady(ctx context.Context) error {
	select {
	case <-e.ready:
		e.initMu.Lock()
		err := e.initErr
		e.initMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) markReady(err error) {
	e.readyOnce.Do(func() {
		e.initMu.Lock()
		e.initErr = err
		e.initMu.Unlock()
		close(e.ready)
	})
}

// Close shuts down the readiness probe, idle HTTP connections, and any managed
// audiocpp_server subprocess.
func (e *Engine) Close() {
	e.cancelInit()
	e.markReady(context.Canceled)
	e.client.CloseIdleConnections()
	if e.proc != nil {
		e.proc.stop()
	}
}

func (e *Engine) waitReady(ctx context.Context) {
	healthClient := &http.Client{
		Transport: e.client.Transport,
		Timeout:   2 * time.Second,
	}
	t := time.NewTicker(150 * time.Millisecond)
	defer t.Stop()

	var procDone <-chan struct{}
	if e.proc != nil {
		procDone = e.proc.done
	}

	check := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+"/health", nil)
		if err != nil {
			return false
		}
		resp, err := healthClient.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}

	if check() {
		e.markReady(nil)
		return
	}
	for {
		select {
		case <-ctx.Done():
			e.markReady(ctx.Err())
			return
		case <-procDone:
			e.markReady(e.proc.err())
			return
		case <-t.C:
			if check() {
				e.markReady(nil)
				return
			}
		}
	}
}

// StartStream opens a full-duplex live transcription stream to audiocpp_server.
//
// We dial the socket directly and frame HTTP/1.1 chunked PCM writes ourselves
// instead of going through net/http.Transport: Go's Transport wraps chunked
// request bodies in a 4 KiB bufio.Writer without flushing per Write, which
// stalls small chunks in user space and adds artificial latency. Writing
// chunks straight to net.Conn delivers every PCM packet immediately, while
// http.ReadResponse handles status/header parsing and response transfer decoding.
func (e *Engine) StartStream(ctx context.Context, opts asr.StreamOpts) (asr.StreamSession, error) {
	q := url.Values{}
	q.Set("model", e.cfg.Model)
	q.Set("sample_rate", "16000")
	q.Set("channels", "1")
	q.Set("sample_format", "s16le")
	// Language hints are optional (GigaAM-v4 is bilingual RU+EN and does not
	// require one); only forward an explicit non-auto hint when provided.
	if opts.Lang != "" && opts.Lang != "auto" {
		q.Set("language", opts.Lang)
	}
	reqPath := "/v1/audio/transcriptions/live?" + q.Encode()

	reqCtx, cancel := context.WithCancel(ctx)
	dialCtx, dialCancel := context.WithTimeout(reqCtx, 5*time.Second)
	conn, hostHdr, err := e.dialLive(dialCtx)
	dialCancel()
	if err != nil {
		cancel()
		return nil, err
	}

	reqHdr := fmt.Sprintf(
		"POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/octet-stream\r\nAccept: text/event-stream\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n",
		reqPath, hostHdr,
	)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, reqHdr); err != nil {
		_ = conn.Close()
		cancel()
		return nil, fmt.Errorf("audiocpp: write request headers: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	s := &streamSession{
		ctx:    reqCtx,
		cancel: cancel,
		conn:   conn,
		pcmCh:  make(chan []byte, 128), // ~4s jitter buffer @ 30ms parec packets
		events: make(chan asr.StreamEvent, 16),
		done:   make(chan struct{}),
	}

	// Closing conn on context cancellation immediately unblocks both reader and writer.
	go func() {
		select {
		case <-reqCtx.Done():
			_ = conn.Close()
		case <-s.done:
		}
	}()

	go s.writeLoop()
	go s.readLoop()
	return s, nil
}

func (e *Engine) dialLive(ctx context.Context) (net.Conn, string, error) {
	var d net.Dialer
	if e.unixSock != "" {
		c, err := d.DialContext(ctx, "unix", e.unixSock)
		return c, "localhost", err
	}
	u, err := url.Parse(e.baseURL)
	if err != nil {
		return nil, "", err
	}
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if u.Scheme == "https" {
			host = net.JoinHostPort(host, "443")
		} else {
			host = net.JoinHostPort(host, "80")
		}
	}
	if u.Scheme == "https" {
		td := &tls.Dialer{NetDialer: &d}
		c, err := td.DialContext(ctx, "tcp", host)
		return c, u.Host, err
	}
	c, err := d.DialContext(ctx, "tcp", host)
	return c, u.Host, err
}

type streamSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	conn      net.Conn
	pcmCh     chan []byte
	closeOnce sync.Once
	closed    sync.Mutex
	isClosed  bool

	events chan asr.StreamEvent
	done   chan struct{}

	resMu   sync.Mutex
	resText string
	resErr  error
}

var _ asr.StreamSession = (*streamSession)(nil)

const streamFlushTimeout = 15 * time.Second

func (s *streamSession) WritePCM(s16le []byte) error {
	if len(s16le) == 0 {
		return nil
	}
	s.closed.Lock()
	defer s.closed.Unlock()
	if s.isClosed {
		return errors.New("audiocpp: stream audio already closed")
	}
	// Non-blocking send: audio.Recorder.readLoop must never stall on a slow or
	// dead server, otherwise Recorder.Stop() would deadlock under Daemon.mu.
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case s.pcmCh <- s16le:
		return nil
	default:
		return errors.New("audiocpp: PCM buffer full (server stalled)")
	}
}

func (s *streamSession) CloseAudio() error {
	s.closeOnce.Do(func() {
		s.closed.Lock()
		s.isClosed = true
		close(s.pcmCh)
		s.closed.Unlock()
	})
	return nil
}

func (s *streamSession) Events() <-chan asr.StreamEvent {
	return s.events
}

func (s *streamSession) Result() (string, error) {
	<-s.done
	s.resMu.Lock()
	defer s.resMu.Unlock()
	return s.resText, s.resErr
}

func (s *streamSession) Cancel() {
	s.cancel()
	_ = s.conn.Close()
	_ = s.CloseAudio()
}

func (s *streamSession) writeLoop() {
	for {
		select {
		case chunk, ok := <-s.pcmCh:
			if !ok {
				// Clean HTTP/1.1 chunked EOF -> server flushes tail and sends transcript.text.done.
				_ = s.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(s.conn, "0\r\n\r\n")
				_ = s.conn.SetReadDeadline(time.Now().Add(streamFlushTimeout))
				return
			}
			// Frame each PCM block as its own HTTP chunk and write directly to the socket.
			hdr := fmt.Sprintf("%x\r\n", len(chunk))
			bufs := net.Buffers{[]byte(hdr), chunk, []byte("\r\n")}
			if _, err := bufs.WriteTo(s.conn); err != nil {
				s.cancel()
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

type ssePayload struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
	Text  string `json:"text"`
	Error any    `json:"error"`
}

func (s *streamSession) readLoop() {
	defer close(s.done)
	defer close(s.events)
	defer s.cancel()
	defer s.conn.Close()

	resp, err := http.ReadResponse(bufio.NewReader(s.conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		if s.ctx.Err() != nil {
			s.setResult("", context.Canceled)
			return
		}
		s.setResult("", fmt.Errorf("audiocpp: read response: %w", err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		s.setResult("", fmt.Errorf("audiocpp: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
		return
	}

	sc := bufio.NewScanner(resp.Body)
	// Allow large final transcript JSON payloads (default 64 KB can clip long dictations).
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var confirmed strings.Builder
	var finalText string
	var gotDone bool
	var sawDoneMarker bool

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" {
			continue
		}
		if raw == "[DONE]" {
			sawDoneMarker = true
			break
		}
		var ev ssePayload
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			fmt.Fprintf(os.Stderr, "[vole] audiocpp: malformed SSE JSON %q: %v\n", raw, err)
			continue
		}
		switch ev.Type {
		case "transcript.text.delta":
			if ev.Delta != "" {
				confirmed.WriteString(ev.Delta)
				s.emit(asr.StreamEvent{Confirmed: confirmed.String()})
			}
		case "transcript.text.partial":
			s.emit(asr.StreamEvent{Confirmed: confirmed.String(), Pending: ev.Text})
		case "transcript.text.done":
			gotDone = true
			finalText = strings.TrimSpace(ev.Text)
			if finalText == "" {
				finalText = strings.TrimSpace(confirmed.String())
			}
			s.emit(asr.StreamEvent{Confirmed: finalText, Final: true})
		case "error":
			s.setResult("", fmt.Errorf("audiocpp: stream error: %v", ev.Error))
			return
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, context.Canceled) || s.ctx.Err() != nil {
			s.setResult("", context.Canceled)
			return
		}
		s.setResult("", fmt.Errorf("audiocpp: read SSE: %w", err))
		return
	}
	if s.ctx.Err() != nil {
		s.setResult("", context.Canceled)
		return
	}
	if !gotDone && !sawDoneMarker {
		s.setResult("", io.ErrUnexpectedEOF)
		return
	}
	if !gotDone {
		finalText = strings.TrimSpace(confirmed.String())
		if finalText != "" {
			s.emit(asr.StreamEvent{Confirmed: finalText, Final: true})
		}
	}
	s.setResult(finalText, nil)
}

func (s *streamSession) emit(ev asr.StreamEvent) {
	select {
	case s.events <- ev:
	default:
		// UI consumer is behind: drop the oldest stale preview and publish the latest
		// so readLoop() can never block.
		select {
		case <-s.events:
		default:
		}
		select {
		case s.events <- ev:
		default:
		}
	}
}

func (s *streamSession) setResult(text string, err error) {
	s.resMu.Lock()
	s.resText = text
	s.resErr = err
	s.resMu.Unlock()
}

// parseEndpoint normalizes "unix:/path", "unix:///path", or "http://host:port"
// into an HTTP base URL and an optional unix socket path.
func parseEndpoint(raw string) (baseURL, unixSock string, err error) {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "unix://"):
		sock := strings.TrimPrefix(raw, "unix://")
		if sock == "" {
			return "", "", fmt.Errorf("audiocpp: empty unix socket path in %q", raw)
		}
		return "http://localhost", sock, nil
	case strings.HasPrefix(raw, "unix:"):
		sock := strings.TrimPrefix(raw, "unix:")
		if sock == "" {
			return "", "", fmt.Errorf("audiocpp: empty unix socket path in %q", raw)
		}
		return "http://localhost", sock, nil
	case strings.HasPrefix(raw, "http://"), strings.HasPrefix(raw, "https://"):
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", "", fmt.Errorf("audiocpp: invalid endpoint URL %q", raw)
		}
		return strings.TrimRight(raw, "/"), "", nil
	default:
		return "", "", fmt.Errorf("audiocpp: unsupported endpoint scheme %q (use http:// or unix:)", raw)
	}
}
