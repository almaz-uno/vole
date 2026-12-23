// Package asr defines the speech-recognition engine abstractions used by the
// daemon. Backends fall into two categories:
//
//   - BatchEngine (e.g. whisper.cpp): transcribes a complete recording after
//     PTT release.
//   - StreamingEngine (e.g. GigaAM-v4 RNN-T via audiocpp_server): consumes live
//     16 kHz mono s16le PCM during recording and emits incremental transcript
//     updates for the overlay, then flushes the short tail on PTT release.
package asr

import "context"

// Engine is the common lifecycle interface for any ASR backend.
type Engine interface {
	// Name identifies the backend for logs and notifications (e.g. "whisper", "gigaam-v4").
	Name() string
	// Ready returns a channel closed once the backend is ready to accept audio.
	Ready() <-chan struct{}
	// Close releases model resources and stops any managed helper processes.
	Close()
}

// TranscribeOpts holds per-utterance parameters for a BatchEngine.
type TranscribeOpts struct {
	Lang    string // language code ("ru", "en", "auto", or "")
	Threads int    // CPU threads for non-GPU stages
	Prompt  string // optional initial_prompt seed (same-language prior utterance)
}

// BatchEngine transcribes a completed 16 kHz mono float32 recording.
type BatchEngine interface {
	Engine
	Transcribe(ctx context.Context, samples []float32, opts TranscribeOpts) (string, error)
}

// StreamOpts holds per-utterance parameters for a StreamingEngine.
type StreamOpts struct {
	Lang string // optional language hint (may be ignored by bilingual models)
}

// StreamEvent carries an incremental transcript update emitted while recording.
type StreamEvent struct {
	Confirmed string // stable finalized prefix
	Pending   string // mutable hypothesis tail (empty for append-only decoders)
	Final     bool   // true for the final event emitted after CloseAudio
}

// StreamSession represents one active streaming dictation.
type StreamSession interface {
	// WritePCM enqueues a raw 16 kHz mono s16le PCM chunk. Safe to call from
	// the audio capture goroutine; returns an error only if the stream has
	// already closed or failed.
	WritePCM(s16le []byte) error
	// CloseAudio signals EOF of the audio input (PTT released) so the backend
	// flushes any buffered audio tail. Safe to call more than once.
	CloseAudio() error
	// Events emits incremental transcript updates and closes once the stream
	// ends (either normally or on error/cancellation).
	Events() <-chan StreamEvent
	// Result blocks until the stream completes after CloseAudio and returns
	// the final transcript text.
	Result() (string, error)
	// Cancel aborts the in-flight stream immediately (silence or user cancel).
	Cancel()
}

// StreamingEngine opens one StreamSession per dictation.
type StreamingEngine interface {
	Engine
	StartStream(ctx context.Context, opts StreamOpts) (StreamSession, error)
}
