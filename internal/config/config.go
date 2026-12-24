// Package config holds vole's configuration: defaults, the
// ~/.config/vole/config.yaml file, and per-setting environment overrides.
package config

import (
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Hotkey describes the PTT binding with Shift-based language switching.
type Hotkey struct {
	Mods      string `yaml:"mods"`       // "Super+Control"
	Key       string `yaml:"key"`        // "d"
	Lang      string `yaml:"lang"`       // language without Shift
	LangShift string `yaml:"lang_shift"` // language while Shift is held
}

// ASRConfig selects and configures the speech-recognition backend.
type ASRConfig struct {
	Engine   string         `yaml:"engine"`   // "whisper" (default) | "audiocpp"
	AudioCPP AudioCPPConfig `yaml:"audiocpp"` // settings when engine=audiocpp
}

// AudioCPPConfig configures the audio.cpp streaming server backend (e.g. GigaAM-v4 RNN-T).
type AudioCPPConfig struct {
	URL             string `yaml:"url"`               // "http://127.0.0.1:8080" or "unix:/path/to.sock"
	Model           string `yaml:"model"`             // registered model ID (default "gigaam-v4")
	FutureContextMs int    `yaml:"future_context_ms"` // Zapformer lookahead: 160 | 320 (default) | 640
	Head            string `yaml:"head"`              // Zapformer head: "e2e" (default) | "raw"
	ServerBin       string `yaml:"server_bin"`        // optional: spawn and manage audiocpp_server
	ModelPath       string `yaml:"model_path"`        // path to .gguf when server_bin is set
	Backend         string `yaml:"backend"`           // "cpu" (default) | "vulkan"
	Threads         int    `yaml:"threads"`           // CPU threads (default 6)
}

// OverlayConfig configures the floating indicator overlay (X11 and Wayland).
type OverlayConfig struct {
	Transcript bool `yaml:"transcript"` // show live transcript below the indicator pill (default true)
	MaxWidth   int  `yaml:"max_width"`  // maximum transcript card width in pixels (default 640)
	MaxLines   int  `yaml:"max_lines"`  // maximum visible lines in the transcript card (default 3)
}

// Config is the full daemon configuration.
type Config struct {
	Hotkey             Hotkey        `yaml:"hotkey"`
	ASR                ASRConfig     `yaml:"asr"`
	Overlay            OverlayConfig `yaml:"overlay"`
	SilenceThreshold   float64       `yaml:"silence_threshold"`
	VADThreshold       float64       `yaml:"vad_threshold"` // Silero speech probability [0,1]; lower = catches quieter/whispered speech
	Model              string        `yaml:"model"`
	VAD                string        `yaml:"vad"`
	Socket             string        `yaml:"socket"`
	Backend            string        `yaml:"backend"`             // input/output backend: auto|x11|wayland
	Inject             string        `yaml:"inject"`              // injection method: auto|type|paste
	PasteKey           string        `yaml:"paste_key"`           // paste keystroke for inject=paste (xdotool key spec); default Shift+Insert
	AutoPaste          bool          `yaml:"auto_paste"`          // inject=paste: auto-paste after dictation (false = copy to clipboard only)
	PostProcess        string        `yaml:"postprocess"`         // path to a post-processing script (stdin=transcript, stdout=improved); empty = off
	PostProcessOn      bool          `yaml:"postprocess_on"`      // run post-processing at startup (runtime-toggled in the tray); default false
	PostProcessTimeout int           `yaml:"postprocess_timeout"` // seconds to let the post-process script run before it is killed (default 30)
	WhisperPrompt      bool          `yaml:"whisper_prompt"`      // seed whisper with the last dictation as initial_prompt (steadies short phrases); default true
	Translate          bool          `yaml:"translate"`           // the alt/shift (dictate-alt) language translates speech to English: whisper transcribes with the primary (dictate) language pinned and the post-process LLM translates the clean source transcript to English; only meaningful with lang_shift: en and a post-process script. Default false
	EnglishInput       bool          `yaml:"english_input"`       // tray toggle: makes the Shift/dictate-alt combo transcribe English speech → English text (with the repair post-process hook) instead of translating Russian→English. The base combo is unaffected (always the base language). Runtime-toggled in the tray; default false.
	Merge              bool          `yaml:"merge"`               // tray toggle: a dictation started while the previous one is still being processed continues it — the new raw transcript is appended to the pending one and the whole text is post-processed again (the in-flight run is abandoned), so a thought can be finished in several takes and lands as one insertion. Runtime-toggled in the tray; default true.
	HistorySize        int           `yaml:"history_size"`        // dictations kept in the history / tray menu
	HistoryFile        string        `yaml:"history_file"`        // path to the dictation history (JSONL)
	DebugRecord        string        `yaml:"debug_record"`        // debug: dump raw recordings near this WAV path (empty = off)
	DebugRecordKeep    int           `yaml:"debug_record_keep"`   // debug: how many recent raw recordings to retain (min 1)
}

// Defaults returns the default configuration (used when no file is present).
func Defaults() Config {
	home := os.Getenv("HOME")
	return Config{
		Hotkey: Hotkey{Mods: "Super+Control", Key: "d", Lang: "ru", LangShift: "en"},
		ASR: ASRConfig{
			Engine: "whisper",
			AudioCPP: AudioCPPConfig{
				Model:           "gigaam-v4",
				ModelPath:       filepath.Join(home, ".local/share/dictation/gigaam/gigaam-v4-rnnt-q8_0.gguf"),
				FutureContextMs: 320,
				Head:            "e2e",
				Backend:         "cpu",
				Threads:         6,
			},
		},
		Overlay: OverlayConfig{
			Transcript: true,
			MaxWidth:   640,
			MaxLines:   3,
		},
		SilenceThreshold:   0.005,
		VADThreshold:       0.3,
		Model:              filepath.Join(home, ".local/share/dictation/whisper.cpp/models/ggml-large-v3.bin"),
		VAD:                filepath.Join(home, ".local/share/dictation/whisper.cpp/models/ggml-silero-v5.1.2.bin"),
		Socket:             socketDefault(),
		Backend:            "auto",
		Inject:             "paste", // clipboard paste: instant, block insert, layout-independent
		AutoPaste:          true,
		PostProcessTimeout: 30,   // generous: cloud/vision post-processing may take several seconds
		WhisperPrompt:      true, // seed whisper with the last dictation — steadies short phrases
		Merge:              true, // continue a dictation that is still being processed instead of starting a new one
		HistorySize:        256,
		HistoryFile:        stateDefault(),
		DebugRecordKeep:    3,
	}
}

// Path is the path to the configuration file.
func Path() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "vole", "config.yaml")
	}
	return filepath.Join(os.Getenv("HOME"), ".config", "vole", "config.yaml")
}

// Load reads the config: defaults ← file (if any) ← environment variables.
func Load() Config {
	c := Defaults()
	if data, err := os.ReadFile(Path()); err == nil {
		_ = yaml.Unmarshal(data, &c) // partial override on top of defaults
	}
	// env has the highest priority (compatibility and quick overrides)
	if v := os.Getenv("VOLE_MODEL"); v != "" {
		c.Model = v
	}
	if v := os.Getenv("VOLE_VAD"); v != "" {
		c.VAD = v
	}
	if v := os.Getenv("VOLE_SOCK"); v != "" {
		c.Socket = v
	}
	if v := os.Getenv("VOLE_BACKEND"); v != "" {
		c.Backend = v
	}
	if v := os.Getenv("VOLE_RECORD"); v != "" {
		c.DebugRecord = v
	}
	if v := os.Getenv("VOLE_POSTPROCESS"); v != "" {
		c.PostProcess = v
	}
	if v := os.Getenv("VOLE_ASR_ENGINE"); v != "" {
		c.ASR.Engine = v
	}
	if v := os.Getenv("VOLE_AUDIOCPP_URL"); v != "" {
		c.ASR.AudioCPP.URL = v
	}
	c.Model = expandHome(c.Model)
	c.VAD = expandHome(c.VAD)
	c.Socket = expandHome(c.Socket)
	c.HistoryFile = expandHome(c.HistoryFile)
	c.DebugRecord = expandHome(c.DebugRecord)
	c.PostProcess = expandHome(c.PostProcess)
	c.ASR.AudioCPP.ServerBin = expandHome(c.ASR.AudioCPP.ServerBin)
	c.ASR.AudioCPP.ModelPath = expandHome(c.ASR.AudioCPP.ModelPath)
	c.ASR.AudioCPP.URL = expandEndpointHome(c.ASR.AudioCPP.URL)
	return c
}

// expandEndpointHome expands ~/ inside unix:~/... endpoints while leaving http(s) URLs untouched.
func expandEndpointHome(raw string) string {
	if strings.HasPrefix(raw, "unix:~/") {
		return "unix:" + expandHome(strings.TrimPrefix(raw, "unix:"))
	}
	if strings.HasPrefix(raw, "unix://~/") {
		return "unix://" + expandHome(strings.TrimPrefix(raw, "unix://"))
	}
	return raw
}

func socketDefault() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "vole.sock")
	}
	return "/tmp/vole.sock"
}

// stateDefault is the default dictation-history path under XDG_STATE_HOME.
func stateDefault() string {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(os.Getenv("HOME"), ".local", "state")
	}
	return filepath.Join(state, "vole", "history.jsonl")
}

// expandHome expands a leading ~/ to the home directory.
func expandHome(p string) string {
	if p == "~" {
		return os.Getenv("HOME")
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(os.Getenv("HOME"), p[2:])
	}
	return p
}
