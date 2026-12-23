package models

import "testing"

func TestURLFor(t *testing.T) {
	cases := []struct {
		path    string
		wantURL string
		wantOK  bool
	}{
		{
			"/tmp/ggml-large-v3.bin",
			"https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3.bin",
			true,
		},
		{
			"/tmp/ggml-silero-v5.1.2.bin",
			"https://huggingface.co/ggml-org/whisper-vad/resolve/main/ggml-silero-v5.1.2.bin",
			true,
		},
		{
			"/tmp/gigaam-v4-rnnt-q8_0.gguf",
			"https://huggingface.co/amx-community/GigaAM-v4-GGUF/resolve/main/gigaam-v4-rnnt-q8_0.gguf",
			true,
		},
		{
			"/tmp/unknown.bin",
			"",
			false,
		},
	}
	for _, tc := range cases {
		got, ok := URLFor(tc.path)
		if ok != tc.wantOK || got != tc.wantURL {
			t.Fatalf("URLFor(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.wantURL, tc.wantOK)
		}
	}
}
