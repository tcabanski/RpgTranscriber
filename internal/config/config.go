package config

import (
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	QwenProvider            = "qwen3-asr"
	LocalASRMaxContextBytes = 16 << 10
	LocalASRMaxAudioSeconds = 60
)

type Config struct {
	ObsidianVaultPath string
	CampaignsDir      string
	WorkDir           string

	CharactersFileName string
	GlossaryFileName   string

	LocalASRURLs                  []string
	TranscriptionTrace            bool
	StopDrainGraceSeconds         int
	TranscriptionRetryAttempts    int
	TranscriptionMaxChunkFailures int

	ContextReviewEnabled        bool
	ContextReviewBaseURL        string
	ContextReviewScanModel      string
	ContextReviewModel          string
	ContextReviewScanEffort     string
	ContextReviewEffort         string
	ContextReviewTimeoutSeconds int

	FFmpegPath            string
	FFprobePath           string
	FLACStartToleranceMS  int
	AudioPreprocess       string
	VADProvider           string
	WebRTCMode            int
	SileroVADThreshold    float64
	VADConcurrency        int
	VADMinSilenceMS       int
	VADSpeechPadMS        int
	VADMinSpeechMS        int
	CampaignMatchMinScore float64
	RequireExactDayNumber bool
}

func Load(path string) (Config, error) {
	if path == "" {
		return Config{}, fmt.Errorf("--config is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, err
	}
	vals, err := ParseFile(abs)
	if err != nil {
		return Config{}, err
	}
	for key := range vals {
		switch key {
		case "AUDIO_PREPROCESS", "CAMPAIGNS_DIR", "CAMPAIGN_MATCH_MIN_SCORE",
			"CHARACTERS_FILE_NAME", "CONTEXT_REVIEW_BASE_URL", "CONTEXT_REVIEW_EFFORT", "CONTEXT_REVIEW_ENABLED",
			"CONTEXT_REVIEW_MODEL", "CONTEXT_REVIEW_SCAN_EFFORT", "CONTEXT_REVIEW_SCAN_MODEL", "CONTEXT_REVIEW_TIMEOUT_SECONDS",
			"FFMPEG_PATH", "FFPROBE_PATH", "FLAC_START_TOLERANCE_MS", "GLOSSARY_FILE_NAME",
			"OBSIDIAN_VAULT_PATH", "QWEN_ASR_URLS", "REQUIRE_EXACT_DAY_NUMBER", "SILERO_VAD_THRESHOLD",
			"STOP_DRAIN_GRACE_SECONDS", "TRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER", "TRANSCRIPTION_RETRY_ATTEMPTS",
			"TRANSCRIPTION_TRACE", "VAD_CONCURRENCY", "VAD_MIN_SILENCE_MS", "VAD_MIN_SPEECH_MS",
			"VAD_PROVIDER", "VAD_SPEECH_PAD_MS", "WEBRTC_MODE", "WORK_DIR":
		default:
			return Config{}, fmt.Errorf("unsupported configuration key %q", key)
		}
	}
	var c Config
	dir := filepath.Dir(abs)
	c.ObsidianVaultPath = resolve(dir, get(vals, "OBSIDIAN_VAULT_PATH", ""))
	c.CampaignsDir = get(vals, "CAMPAIGNS_DIR", "RPG/Campaigns")
	c.WorkDir = resolve(dir, get(vals, "WORK_DIR", "./.work/rpg-transcriber"))
	c.CharactersFileName = get(vals, "CHARACTERS_FILE_NAME", "Cast.md")
	c.GlossaryFileName = get(vals, "GLOSSARY_FILE_NAME", "Glossary.md")
	c.TranscriptionTrace, err = strconv.ParseBool(get(vals, "TRANSCRIPTION_TRACE", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("TRANSCRIPTION_TRACE must be a boolean")
	}
	c.StopDrainGraceSeconds = 30
	c.ContextReviewEnabled, err = strconv.ParseBool(get(vals, "CONTEXT_REVIEW_ENABLED", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("CONTEXT_REVIEW_ENABLED must be a boolean")
	}
	c.ContextReviewBaseURL = get(vals, "CONTEXT_REVIEW_BASE_URL", "")
	c.ContextReviewScanModel = get(vals, "CONTEXT_REVIEW_SCAN_MODEL", "")
	c.ContextReviewModel = get(vals, "CONTEXT_REVIEW_MODEL", "")
	c.ContextReviewScanEffort = get(vals, "CONTEXT_REVIEW_SCAN_EFFORT", "omit")
	c.ContextReviewEffort = get(vals, "CONTEXT_REVIEW_EFFORT", "omit")
	c.ContextReviewTimeoutSeconds, err = strconv.Atoi(get(vals, "CONTEXT_REVIEW_TIMEOUT_SECONDS", "120"))
	if err != nil {
		return Config{}, fmt.Errorf("CONTEXT_REVIEW_TIMEOUT_SECONDS must be a positive integer")
	}
	c.FFmpegPath = get(vals, "FFMPEG_PATH", "ffmpeg")
	c.FFprobePath = get(vals, "FFPROBE_PATH", "ffprobe")
	c.FLACStartToleranceMS = 1
	c.VADProvider = strings.ToLower(get(vals, "VAD_PROVIDER", "silero"))
	c.AudioPreprocess = get(vals, "AUDIO_PREPROCESS", "none")
	if c.AudioPreprocess == "" {
		return Config{}, fmt.Errorf("AUDIO_PREPROCESS must be none or highpass-rms")
	}
	c.WebRTCMode, err = strconv.Atoi(get(vals, "WEBRTC_MODE", "2"))
	if err != nil {
		return Config{}, fmt.Errorf("WEBRTC_MODE must be an integer between 0 and 3")
	}
	c.VADConcurrency = min(runtime.GOMAXPROCS(0), 8)
	c.VADMinSilenceMS = 500
	c.VADSpeechPadMS = 200
	c.VADMinSpeechMS = 64
	if c.VADProvider == "webrtc" {
		c.VADMinSpeechMS = 100
	}
	c.CampaignMatchMinScore, err = strconv.ParseFloat(get(vals, "CAMPAIGN_MATCH_MIN_SCORE", "0.70"), 64)
	if err != nil {
		return Config{}, fmt.Errorf("CAMPAIGN_MATCH_MIN_SCORE must be a number")
	}
	c.RequireExactDayNumber, err = strconv.ParseBool(get(vals, "REQUIRE_EXACT_DAY_NUMBER", "true"))
	if err != nil {
		return Config{}, fmt.Errorf("REQUIRE_EXACT_DAY_NUMBER must be a boolean")
	}
	c.LocalASRURLs, err = parseLocalASRURLs(get(vals, "QWEN_ASR_URLS", ""))
	if err != nil {
		return Config{}, err
	}
	c.TranscriptionRetryAttempts = 2
	c.TranscriptionMaxChunkFailures = 3
	for _, setting := range []struct {
		key  string
		dest *int
	}{
		{"TRANSCRIPTION_RETRY_ATTEMPTS", &c.TranscriptionRetryAttempts},
		{"TRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER", &c.TranscriptionMaxChunkFailures},
		{"STOP_DRAIN_GRACE_SECONDS", &c.StopDrainGraceSeconds},
		{"FLAC_START_TOLERANCE_MS", &c.FLACStartToleranceMS},
		{"VAD_CONCURRENCY", &c.VADConcurrency},
		{"VAD_MIN_SPEECH_MS", &c.VADMinSpeechMS},
		{"VAD_MIN_SILENCE_MS", &c.VADMinSilenceMS},
		{"VAD_SPEECH_PAD_MS", &c.VADSpeechPadMS},
	} {
		if raw, ok := vals[setting.key]; ok {
			*setting.dest, err = strconv.Atoi(raw)
			if err != nil {
				return Config{}, fmt.Errorf("%s must be an integer", setting.key)
			}
		}
	}
	c.SileroVADThreshold, err = strconv.ParseFloat(get(vals, "SILERO_VAD_THRESHOLD", "0.35"), 64)
	if err != nil {
		return Config{}, fmt.Errorf("SILERO_VAD_THRESHOLD must be a number")
	}

	return c, c.Validate()
}

func (c Config) CampaignRoot() string {
	return filepath.Join(c.ObsidianVaultPath, filepath.FromSlash(c.CampaignsDir))
}

// ValidateAudioPreprocess also accepts the zero value for programmatic configs.
func (c Config) ValidateAudioPreprocess() error {
	switch c.AudioPreprocess {
	case "", "none":
		return nil
	case "highpass-rms":
		if c.VADProvider != "" && c.VADProvider != "silero" {
			return fmt.Errorf("AUDIO_PREPROCESS=highpass-rms requires silero")
		}
		return nil
	default:
		return fmt.Errorf("AUDIO_PREPROCESS must be none or highpass-rms")
	}
}

func (c Config) Validate() error {
	if err := c.ValidateAudioPreprocess(); err != nil {
		return err
	}
	if c.ObsidianVaultPath == "" {
		return fmt.Errorf("OBSIDIAN_VAULT_PATH is required")
	}
	if _, err := parseLocalASRURLs(strings.Join(c.LocalASRURLs, ",")); err != nil {
		return err
	}
	if c.VADProvider != "silero" && c.VADProvider != "webrtc" && c.VADProvider != "hybrid" {
		return fmt.Errorf("VAD_PROVIDER must be silero, webrtc or hybrid")
	}
	if c.VADMinSpeechMS < 0 || c.VADMinSpeechMS > 250 {
		return fmt.Errorf("VAD_MIN_SPEECH_MS must be between 0 and 250")
	}
	if c.VADMinSilenceMS < 0 || c.VADSpeechPadMS < 0 || int64(max(c.VADMinSilenceMS, c.VADSpeechPadMS)) > math.MaxInt64/int64(time.Millisecond) {
		return fmt.Errorf("VAD_MIN_SILENCE_MS and VAD_SPEECH_PAD_MS must be nonnegative and within duration range")
	}
	if c.TranscriptionRetryAttempts < 0 {
		return fmt.Errorf("TRANSCRIPTION_RETRY_ATTEMPTS must be at least 0")
	}
	if c.TranscriptionMaxChunkFailures < 1 {
		return fmt.Errorf("TRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER must be at least 1")
	}
	if c.StopDrainGraceSeconds < 0 || int64(c.StopDrainGraceSeconds) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("STOP_DRAIN_GRACE_SECONDS out of range")
	}
	if c.WebRTCMode < 0 || c.WebRTCMode > 3 {
		return fmt.Errorf("WEBRTC_MODE must be between 0 and 3")
	}
	if math.IsNaN(c.SileroVADThreshold) || c.SileroVADThreshold < 0 || c.SileroVADThreshold > 1 {
		return fmt.Errorf("SILERO_VAD_THRESHOLD must be between 0 and 1")
	}
	if c.VADConcurrency < 1 {
		return fmt.Errorf("VAD_CONCURRENCY must be at least 1")
	}
	if c.FLACStartToleranceMS < 0 || int64(c.FLACStartToleranceMS) > math.MaxInt64/int64(time.Millisecond) {
		return fmt.Errorf("FLAC_START_TOLERANCE_MS must be nonnegative and within duration range")
	}
	if math.IsNaN(c.CampaignMatchMinScore) || c.CampaignMatchMinScore < 0 || c.CampaignMatchMinScore > 1 {
		return fmt.Errorf("CAMPAIGN_MATCH_MIN_SCORE must be between 0 and 1")
	}
	return c.validateContextReview()
}

func parseLocalASRURLs(value string) ([]string, error) {
	var urls []string
	seen := map[string]bool{}
	for i, entry := range strings.Split(value, ",") {
		endpoint := LocalASREndpoint(strings.TrimSpace(entry))
		if endpoint == "" {
			return nil, fmt.Errorf("QWEN_ASR_URLS entry %d must be http://127.0.0.1:port", i+1)
		}
		if seen[endpoint] {
			return nil, fmt.Errorf("QWEN_ASR_URLS contains duplicate endpoint %s", endpoint)
		}
		seen[endpoint] = true
		urls = append(urls, endpoint)
	}
	return urls, nil
}

// LocalASREndpoint returns the canonical loopback origin, or empty for invalid input.
func LocalASREndpoint(raw string) string {
	const prefix = "http://127.0.0.1:"
	port, ok := strings.CutPrefix(raw, prefix)
	n, err := strconv.ParseUint(port, 10, 16)
	if !ok || err != nil || n == 0 {
		return ""
	}
	return prefix + strconv.FormatUint(n, 10)
}

func (c Config) validateContextReview() error {
	if c.ContextReviewEnabled && c.ContextReviewBaseURL == "" {
		return fmt.Errorf("CONTEXT_REVIEW_BASE_URL is required when contextual review is enabled")
	}
	if c.ContextReviewBaseURL != "" {
		if err := ValidateContextReviewBaseURL(c.ContextReviewBaseURL); err != nil {
			return err
		}
	}
	if c.ContextReviewEnabled && (strings.TrimSpace(c.ContextReviewScanModel) == "" || strings.TrimSpace(c.ContextReviewModel) == "") {
		return fmt.Errorf("CONTEXT_REVIEW_SCAN_MODEL and CONTEXT_REVIEW_MODEL must not be empty")
	}
	for _, setting := range []struct{ name, value string }{
		{"CONTEXT_REVIEW_SCAN_EFFORT", c.ContextReviewScanEffort},
		{"CONTEXT_REVIEW_EFFORT", c.ContextReviewEffort},
	} {
		switch setting.value {
		case "omit", "none", "minimal", "low", "medium", "high", "xhigh":
		default:
			return fmt.Errorf("%s must be omit, none, minimal, low, medium, high or xhigh", setting.name)
		}
	}
	if c.ContextReviewTimeoutSeconds <= 0 || int64(c.ContextReviewTimeoutSeconds) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("CONTEXT_REVIEW_TIMEOUT_SECONDS must be a positive integer within the supported duration range")
	}
	return nil
}

// ValidateContextReviewBaseURL validates a nonempty base URL for contextual review.
func ValidateContextReviewBaseURL(baseURL string) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(baseURL, "#") {
		return fmt.Errorf("CONTEXT_REVIEW_BASE_URL must be an absolute URL without userinfo, query or fragment")
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	loopback := ip.IsLoopback() && ip.Zone() == ""
	if u.Scheme != "http" || !loopback {
		return fmt.Errorf("CONTEXT_REVIEW_BASE_URL must use explicit loopback HTTP")
	}
	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("CONTEXT_REVIEW_BASE_URL has an invalid port")
		}
	}
	return nil
}

func resolve(base, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Clean(filepath.Join(base, p))
}
func get(m map[string]string, k, d string) string {
	if v, ok := m[k]; ok {
		return v
	}
	return d
}
