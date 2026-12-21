package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadResolvesRelativePaths(t *testing.T) {
	previous := runtime.GOMAXPROCS(12)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	dir := t.TempDir()
	path := filepath.Join(dir, "rpg-transcriber.env")
	if err := os.WriteFile(path, []byte("OBSIDIAN_VAULT_PATH=./vault\nWORK_DIR=./work\nQWEN_ASR_URLS=http://127.0.0.1:8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkDir != filepath.Join(dir, "work") || cfg.ObsidianVaultPath != filepath.Join(dir, "vault") {
		t.Fatalf("paths not resolved: %+v", cfg)
	}
	if strings.Join(cfg.LocalASRURLs, ",") != "http://127.0.0.1:8080" {
		t.Fatalf("transcription config not parsed: %+v", cfg)
	}
	if cfg.AudioPreprocess != "none" || cfg.VADProvider != "silero" || cfg.WebRTCMode != 2 || cfg.SileroVADThreshold != 0.35 || cfg.VADMinSpeechMS != 64 || cfg.VADConcurrency != 8 {
		t.Fatalf("silero defaults not parsed: %+v", cfg)
	}
	if cfg.TranscriptionTrace {
		t.Fatal("TranscriptionTrace defaulted true")
	}
	if cfg.StopDrainGraceSeconds != 30 {
		t.Fatalf("StopDrainGraceSeconds=%d, want 30", cfg.StopDrainGraceSeconds)
	}
}

func TestLoadQwen(t *testing.T) {
	for _, tc := range []struct {
		name, urls, settings string
		valid                bool
	}{
		{"endpoints", "http://127.0.0.1:8111, http://127.0.0.1:08112", "VAD_CONCURRENCY=9\nTRANSCRIPTION_RETRY_ATTEMPTS=4\nTRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER=5\n", true},
		{"missing", "", "", false},
		{"retired secrets", "http://127.0.0.1:8111", "SECRETS_ENV_FILE=missing.env\n", false},
		{"retired provider", "http://127.0.0.1:8111", "TRANSCRIPTION_PROVIDER=whisper.cpp\n", false},
		{"duplicate", "http://127.0.0.1:8111,http://127.0.0.1:08111", "", false},
		{"empty entry", "http://127.0.0.1:8111,", "", false},
		{"hostname", "http://localhost:8111", "", false},
		{"external", "http://192.0.2.1:8111", "", false},
		{"https", "https://127.0.0.1:8111", "", false},
		{"missing port", "http://127.0.0.1", "", false},
		{"zero port", "http://127.0.0.1:0", "", false},
		{"overflow port", "http://127.0.0.1:65536", "", false},
		{"userinfo", "http://user:secret@127.0.0.1:8111", "", false},
		{"path", "http://127.0.0.1:8111/", "", false},
		{"query", "http://127.0.0.1:8111?secret", "", false},
		{"fragment", "http://127.0.0.1:8111#secret", "", false},
		{"retired remote setting", "http://127.0.0.1:8111", "OPENAI_TRANSCRIPTION_URL=https://example.test\n", false},
		{"retired slots", "http://127.0.0.1:8111", "OPENAI_TRANSCRIPTION_CONCURRENCY=1\n", false},
		{"retired malformed slots", "http://127.0.0.1:8111", "OPENAI_TRANSCRIPTION_CONCURRENCY=abc\n", false},
		{"retired cache", "http://127.0.0.1:8111", "CACHE_DIR=./cache\n", false},
		{"retired VAD", "http://127.0.0.1:8111", "VAD_PROVIDER=ffmpeg\n", false},
		{"retired silencedetect", "http://127.0.0.1:8111", "VAD_PROVIDER=silencedetect\n", false},
		{"hybrid invalid speech", "http://127.0.0.1:8111", "VAD_PROVIDER=hybrid\nVAD_MIN_SPEECH_MS=251\n", false},
		{"hybrid invalid threshold", "http://127.0.0.1:8111", "VAD_PROVIDER=hybrid\nSILERO_VAD_THRESHOLD=1.1\n", false},
		{"long speech", "http://127.0.0.1:8111", "VAD_MIN_SPEECH_MS=1000\n", false},
		{"negative padding", "http://127.0.0.1:8111", "VAD_SPEECH_PAD_MS=-1\n", false},
		{"overflow padding", "http://127.0.0.1:8111", "VAD_SPEECH_PAD_MS=9223372036855\n", false},
		{"malformed VAD concurrency", "http://127.0.0.1:8111", "VAD_CONCURRENCY=auto\n", false},
		{"malformed retries", "http://127.0.0.1:8111", "TRANSCRIPTION_RETRY_ATTEMPTS=abc\n", false},
		{"negative retries", "http://127.0.0.1:8111", "TRANSCRIPTION_RETRY_ATTEMPTS=-1\n", false},
		{"zero failures", "http://127.0.0.1:8111", "TRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER=0\n", false},
		{"negative speech", "http://127.0.0.1:8111", "VAD_MIN_SPEECH_MS=-1\n", false},
		{"nan threshold", "http://127.0.0.1:8111", "SILERO_VAD_THRESHOLD=NaN\n", false},
		{"rate", "http://127.0.0.1:8111", "AUDIO_SAMPLE_RATE=8000\n", false},
		{"channels", "http://127.0.0.1:8111", "AUDIO_CHANNELS=2\n", false},
		{"format", "http://127.0.0.1:8111", "AUDIO_UPLOAD_FORMAT=flac\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rpg-transcriber.env")
			data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=" + tc.urls + "\n" + tc.settings
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, got %v", tc.valid, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe validation error: %v", err)
			}
			if tc.valid && (cfg.VADConcurrency != 9 || cfg.TranscriptionRetryAttempts != 4 || cfg.TranscriptionMaxChunkFailures != 5 || strings.Join(cfg.LocalASRURLs, ",") != "http://127.0.0.1:8111,http://127.0.0.1:8112" || cfg.VADMinSpeechMS != 64 || cfg.VADProvider != "silero") {
				t.Fatalf("unexpected Qwen config: %+v", cfg)
			}
		})
	}
}

func TestLocalASRIsNotAProviderAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpg-transcriber.env")
	if err := os.WriteFile(path, []byte("OBSIDIAN_VAULT_PATH=./vault\nTRANSCRIPTION_PROVIDER=local-asr\nLOCAL_ASR_URLS=http://127.0.0.1:8111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("unexpected legacy provider alias")
	}
}

func TestLoadWebRTCMode(t *testing.T) {
	for _, provider := range []string{"webrtc", "hybrid"} {
		for _, tc := range []struct {
			mode string
			want int
		}{
			{"", 2}, {"0", 0}, {"1", 1}, {"2", 2}, {"3", 3}, {"-1", -1}, {"4", -1}, {"abc", -1}, {"2.5", -1},
		} {
			t.Run(provider+"/"+tc.mode, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.env")
				data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8111\nVAD_PROVIDER=" + provider + "\n"
				if tc.mode != "" {
					data += "WEBRTC_MODE=" + tc.mode + "\n"
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				cfg, err := Load(path)
				if tc.want < 0 {
					if err == nil || !strings.Contains(err.Error(), "WEBRTC_MODE") {
						t.Fatalf("invalid mode: %v", err)
					}
				} else if err != nil || cfg.VADProvider != provider || cfg.WebRTCMode != tc.want {
					t.Fatalf("mode=%d provider=%s err=%v", cfg.WebRTCMode, cfg.VADProvider, err)
				}
			})
		}
	}
}

func TestAudioPreprocess(t *testing.T) {
	for _, tc := range []struct {
		value, provider string
		valid           bool
	}{
		{"none", "webrtc", true}, {"highpass-rms", "silero", true},
		{"highpass-rms", "hybrid", false}, {"highpass-rms", "webrtc", false},
		{"unknown", "silero", false}, {"", "silero", false},
	} {
		t.Run(tc.value+"/"+tc.provider, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.env")
			data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8111\nVAD_PROVIDER=" + tc.provider + "\nAUDIO_PREPROCESS=" + tc.value + "\n"
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if (err == nil) != tc.valid || tc.valid && cfg.AudioPreprocess != tc.value {
				t.Fatalf("mode=%q err=%v", cfg.AudioPreprocess, err)
			}
		})
	}
}

func TestVADDefaultsAndOverrides(t *testing.T) {
	previous := runtime.GOMAXPROCS(3)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, tc := range []struct {
		provider  string
		minSpeech int
	}{
		{"silero", 64}, {"hybrid", 64}, {"webrtc", 100},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.env")
			data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8111\nVAD_PROVIDER=" + tc.provider + "\n"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil || cfg.VADProvider != tc.provider || cfg.VADMinSpeechMS != tc.minSpeech || cfg.SileroVADThreshold != 0.35 || cfg.WebRTCMode != 2 || cfg.VADMinSilenceMS != 500 || cfg.VADSpeechPadMS != 200 || cfg.VADConcurrency != 3 {
				t.Fatalf("unexpected defaults: %+v, err=%v", cfg, err)
			}
			data += "VAD_MIN_SPEECH_MS=0\nSILERO_VAD_THRESHOLD=0.4\nWEBRTC_MODE=1\nVAD_MIN_SILENCE_MS=300\nVAD_SPEECH_PAD_MS=50\nVAD_CONCURRENCY=9\n"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err = Load(path)
			if err != nil || cfg.VADProvider != tc.provider || cfg.VADMinSpeechMS != 0 || cfg.SileroVADThreshold != 0.4 || cfg.WebRTCMode != 1 || cfg.VADMinSilenceMS != 300 || cfg.VADSpeechPadMS != 50 || cfg.VADConcurrency != 9 {
				t.Fatalf("unexpected overrides: %+v, err=%v", cfg, err)
			}
		})
	}
}

func TestLoadRejectsInvalidVADProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rpg-transcriber.env")
	data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8080\nVAD_PROVIDER=bad\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid VAD provider error")
	}
}

func TestContextReviewDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpg-transcriber.env")
	if err := os.WriteFile(path, []byte("OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContextReviewEnabled || cfg.ContextReviewBaseURL != "" || cfg.ContextReviewScanModel != "" || cfg.ContextReviewModel != "" || cfg.ContextReviewScanEffort != "omit" || cfg.ContextReviewEffort != "omit" || cfg.ContextReviewTimeoutSeconds != 120 {
		t.Fatalf("unexpected contextual review defaults: %+v", cfg)
	}
}

func TestContextReviewConfig(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:8080/v1", "http://[::1]:8080/v1"} {
		t.Run(base, func(t *testing.T) {
			if err := ValidateContextReviewBaseURL(base); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "rpg-transcriber.env")
			data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8080\nCONTEXT_REVIEW_ENABLED=true\nCONTEXT_REVIEW_BASE_URL=" + base + "\nCONTEXT_REVIEW_SCAN_MODEL=provider-scan/combo\nCONTEXT_REVIEW_MODEL=custom-review\nCONTEXT_REVIEW_SCAN_EFFORT=omit\nCONTEXT_REVIEW_EFFORT=high\nCONTEXT_REVIEW_TIMEOUT_SECONDS=17\n"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			// Loading valid configuration does not require a key, even if enabled.
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.ContextReviewEnabled || cfg.ContextReviewBaseURL != base || cfg.ContextReviewScanModel != "provider-scan/combo" || cfg.ContextReviewModel != "custom-review" || cfg.ContextReviewScanEffort != "omit" || cfg.ContextReviewEffort != "high" || cfg.ContextReviewTimeoutSeconds != 17 {
				t.Fatalf("unexpected contextual review configuration: %+v", cfg)
			}
		})
	}
}

func TestContextReviewInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"ENABLED", "maybe"},
		{"BASE_URL", ""},
		{"BASE_URL", "https://review.example.test/v1"},
		{"BASE_URL", "http://localhost:8080/v1"},
		{"BASE_URL", "http://127.0.0.1:65536/v1"},
		{"BASE_URL", "/v1"},
		{"BASE_URL", "ftp://localhost/v1"},
		{"BASE_URL", "http://review.example.test/v1"},
		{"BASE_URL", "http://localhost.example.test/v1"},
		{"BASE_URL", "http://127.0.0.1.example.test/v1"},
		{"BASE_URL", "http://0.0.0.0/v1"},
		{"BASE_URL", "https://user:secret@review.example.test/v1"},
		{"BASE_URL", "https://review.example.test/v1?secret=secret"},
		{"BASE_URL", "https://review.example.test/v1?"},
		{"BASE_URL", "https://review.example.test/v1#"},
		{"BASE_URL", "https://review.example.test/v1#secret"},
		{"BASE_URL", "https://review.example.test:65536/v1"},
		{"API_KEY_ENV", ""},
		{"API_KEY_ENV", "secret-key"},
		{"SCAN_MODEL", ""},
		{"MODEL", ""},
		{"SCAN_EFFORT", "invalid"},
		{"EFFORT", ""},
		{"TIMEOUT_SECONDS", ""},
		{"TIMEOUT_SECONDS", "abc"},
		{"TIMEOUT_SECONDS", "0"},
		{"TIMEOUT_SECONDS", "-1"},
		{"TIMEOUT_SECONDS", "9223372037"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rpg-transcriber.env")
			data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8080\nCONTEXT_REVIEW_ENABLED=true\nCONTEXT_REVIEW_BASE_URL=http://127.0.0.1:8080/v1\nCONTEXT_REVIEW_SCAN_MODEL=scan\nCONTEXT_REVIEW_MODEL=review\nCONTEXT_REVIEW_" + tc.name + "=" + tc.value + "\n"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), "CONTEXT_REVIEW_"+tc.name) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("expected safe validation error for %s, got %v", tc.name, err)
			}
			if tc.name == "BASE_URL" {
				if err := ValidateContextReviewBaseURL(tc.value); err == nil || strings.Contains(err.Error(), "secret") {
					t.Fatalf("expected safe base URL validation error, got %v", err)
				}
			}
		})
	}
}

func TestLoadRejectsInvalidVADConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rpg-transcriber.env")
	data := "OBSIDIAN_VAULT_PATH=./vault\nQWEN_ASR_URLS=http://127.0.0.1:8080\nVAD_CONCURRENCY=0\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid VAD concurrency error")
	}
}
