package transcribe

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

const (
	localASRMaxAudioBytes    = 4 << 20
	localASRMaxResponseBytes = 1 << 20
	// ponytail: conservative prompt ceiling, not a tokenizer or server context guarantee.
	// Revisit with measured Qwen token budgets if longer glossaries are needed.
	localASRContextBytes = 1024
	localASRContextTerms = 32
)

var localASRHTTP = http.Client{
	Transport:     &http.Transport{}, // No proxy, including from the environment.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       5 * time.Minute,
}

type LocalASR struct {
	Endpoint string
	Context  string
}

func (q LocalASR) Transcribe(ctx context.Context, in AudioInput, opts Options) ([]model.Segment, error) {
	if opts.Review != nil {
		*opts.Review = ReviewEvidence{}
	}
	if opts.OutputDir != "" {
		for _, name := range []string{"qwen-asr-response.json", "qwen-asr-unprompted-response.json", "qwen-review.json"} {
			if err := os.Remove(filepath.Join(opts.OutputDir, name)); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	if in.Duration <= 0 || in.Duration > config.LocalASRMaxAudioSeconds*time.Second {
		return nil, fmt.Errorf("local-asr audio duration must be positive and at most %d seconds", config.LocalASRMaxAudioSeconds)
	}
	f, err := os.Open(in.Path)
	if err != nil {
		return nil, fmt.Errorf("local-asr cannot open chunk: %w", err)
	}
	defer f.Close()
	audio, err := io.ReadAll(io.LimitReader(f, localASRMaxAudioBytes+1))
	if err != nil {
		return nil, fmt.Errorf("local-asr cannot read chunk: %w", err)
	}
	return q.infer(ctx, audio, in, opts)
}

func (q LocalASR) Probe(ctx context.Context) error {
	// 250 ms synthetic 400 Hz triangle tone; all-zero PCM skips model inference.
	const samples = 4000
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	binary.Write(&wav, binary.LittleEndian, uint32(36+2*samples))
	wav.WriteString("WAVEfmt ")
	binary.Write(&wav, binary.LittleEndian, []uint16{16, 0, 1, 1, 16000, 0, 32000, 0, 2, 16})
	wav.WriteString("data")
	binary.Write(&wav, binary.LittleEndian, uint32(2*samples))
	for i := 0; i < samples; i++ {
		// Peak amplitude 320 (~1% of full-scale PCM).
		binary.Write(&wav, binary.LittleEndian, int16(32*min(i%40, 40-i%40)-320))
	}
	_, _, err := q.reading(ctx, wav.Bytes(), AudioInput{Duration: 250 * time.Millisecond}, "", "")
	return err
}

// FitContext returns the size of the prefix that fits; terms[kept:] is the exact omitted suffix.
func (q LocalASR) FitContext(ctx context.Context, terms []string) (kept int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if text := strings.Join(terms, ", "); len(text) > config.LocalASRMaxContextBytes || !utf8.ValidString(text) {
		return 0, fmt.Errorf("invalid local-asr context")
	}
	for n := min(len(terms), localASRContextTerms); n > 0; n-- {
		if len(strings.Join(terms[:n], ", ")) <= localASRContextBytes {
			return n, nil
		}
	}
	return 0, nil
}

func (q LocalASR) infer(ctx context.Context, audio []byte, in AudioInput, opts Options) ([]model.Segment, error) {
	if len(audio) == 0 || len(audio) > localASRMaxAudioBytes {
		return nil, fmt.Errorf("local-asr audio must be 1 to %d bytes", localASRMaxAudioBytes)
	}
	segments, evidence, err := q.reading(ctx, audio, in, opts.OutputDir, "qwen-asr-response.json")
	if err != nil {
		return nil, err
	}
	decision := "advisory"
	rms := qwenWAVRMS(audio)
	quiet := rms != nil && *rms <= 184 // approximately -45 dBFS
	reason, quarantine := qwenSuspicion(evidence.Primary, q.Context, in.Duration, quiet)
	unpromptedAttempted := false
	if glossaryEcho(evidence.Primary, q.Context) || qwenGlossaryCopy(evidence.Primary, q.Context, in.Duration) {
		evidence.ReviewReason = "glossary_echo"
		segments = nil
		decision = "suppress"
	} else if reason != "" {
		if evidence.ReviewReason != "" {
			reason = evidence.ReviewReason + "," + reason
		}
		evidence.ReviewReason = reason
		if strings.TrimSpace(q.Context) != "" {
			unpromptedAttempted = true
			unprompted := q
			unprompted.Context = ""
			_, alternate, err := unprompted.reading(ctx, audio, in, opts.OutputDir, "qwen-asr-unprompted-response.json")
			if err != nil {
				return nil, err
			}
			evidence.Alternate = alternate.Primary
		}
		if quarantine {
			// Preserve the full reading privately, including any real speech tail.
			segments[0].Text = "[unclear]"
			decision = "quarantine"
		}
	}
	if opts.OutputDir != "" {
		// Always replace the advisory on success, including after a clean retry.
		audit := struct {
			Speaker             string   `json:"speaker"`
			ClipStartMS         int64    `json:"clip_start_ms"`
			Primary             string   `json:"primary"`
			Alternate           string   `json:"alternate"`
			ReviewReason        string   `json:"review_reason"`
			Decision            string   `json:"decision"`
			Review              bool     `json:"review"`
			UnpromptedAttempted bool     `json:"unprompted_attempted"`
			WAVRMS              *float64 `json:"wav_rms,omitempty"`
		}{in.Speaker, in.Start.Milliseconds(), evidence.Primary, evidence.Alternate, evidence.ReviewReason, decision, evidence.ReviewReason != "" || evidence.Alternate != "", unpromptedAttempted, rms}
		if err := cache.WriteJSON(filepath.Join(opts.OutputDir, "qwen-review.json"), audit); err != nil {
			return nil, err
		}
	}
	if opts.Review != nil {
		*opts.Review = evidence
	}
	return segments, nil
}

func (q LocalASR) reading(ctx context.Context, audio []byte, in AudioInput, dir, name string) ([]model.Segment, ReviewEvidence, error) {
	var evidence ReviewEvidence
	if len(q.Context) > localASRContextBytes || !utf8.ValidString(q.Context) {
		return nil, evidence, fmt.Errorf("invalid local-asr context")
	}
	resp, err := q.post(ctx, audio)
	if err != nil {
		return nil, evidence, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, localASRMaxResponseBytes+1))
	if err == nil && len(data) <= localASRMaxResponseBytes && len(data) != 0 && dir != "" {
		if err := cache.AtomicWrite(filepath.Join(dir, name), data); err != nil {
			return nil, evidence, err
		}
	}
	if err != nil {
		return nil, evidence, localASRTransportError(err)
	}
	if status := localASRStatus(resp.StatusCode); status != nil {
		return nil, evidence, status
	}
	return localASRSegments(data, in.Duration, in.Speaker)
}

func (q LocalASR) post(ctx context.Context, audio []byte) (*http.Response, error) {
	endpoint := config.LocalASREndpoint(q.Endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("invalid local-asr loopback endpoint")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "clip.wav")
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(audio); err != nil {
		return nil, err
	}
	if q.Context != "" {
		if err := form.WriteField("prompt", q.Context); err != nil {
			return nil, err
		}
	}
	if err := form.WriteField("response_format", "json"); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/audio/transcriptions", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := localASRHTTP.Do(req)
	if err != nil {
		return nil, localASRTransportError(err)
	}
	return resp, nil
}

// HTTP parser errors can embed arbitrary bytes from a worker's response.
func localASRTransportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return fmt.Errorf("local-asr HTTP transport failed")
}

func localASRStatus(code int) error {
	if code == http.StatusOK {
		return nil
	}
	// Do not log worker response bodies; they may contain transcription data.
	message := http.StatusText(code)
	if code == http.StatusUnprocessableEntity {
		message = "llama-server rejected audio or prompt; check model and context settings"
	}
	return HTTPStatusError{Provider: config.QwenProvider, StatusCode: code, Body: message}
}

func localASRSegments(data []byte, duration time.Duration, speaker string) ([]model.Segment, ReviewEvidence, error) {
	var evidence ReviewEvidence
	if len(data) > localASRMaxResponseBytes || !utf8.Valid(data) {
		return nil, evidence, fmt.Errorf("invalid local-asr response body")
	}
	// llama-server JSON is a text object with optional completion metadata,
	// not Whisper verbose JSON, chat completions, or the retired Python worker protocol.
	var reply map[string]json.RawMessage
	var text *string
	if json.Unmarshal(data, &reply) != nil || json.Unmarshal(reply["text"], &text) != nil || text == nil {
		return nil, evidence, fmt.Errorf("invalid local-asr text response")
	}
	for key, value := range reply {
		switch key {
		case "text":
			continue
		case "type":
			var kind string
			if json.Unmarshal(value, &kind) == nil && kind == "transcript.text.done" {
				continue
			}
		case "usage":
			// RawMessage already contains valid JSON; only an object is allowed.
			if value[0] == '{' {
				continue
			}
		}
		return nil, evidence, fmt.Errorf("invalid local-asr text response")
	}
	evidence.Primary = cleanASRText(*text)
	if evidence.Primary == "" {
		evidence.ReviewReason = "empty_speech"
		return nil, evidence, nil
	}
	for _, r := range evidence.Primary {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			evidence.ReviewReason = "unexpected_script"
			break
		}
	}
	// The upstream route provides no alignment; generate adds the clip offset.
	return []model.Segment{{Start: 0, End: duration, Text: evidence.Primary, Speaker: speaker}}, evidence, nil
}

func cleanASRText(text string) string {
	text = strings.TrimSpace(text)
	if header, speech, ok := strings.Cut(text, "<asr_text>"); ok && (header == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(header)), "language ")) {
		return strings.TrimSpace(speech)
	}
	if strings.EqualFold(text, "language None") {
		return ""
	}
	return text
}

// ponytail: suppress only obvious list recitation, not ordinary speech that
// mentions glossary terms. More ambiguous repeats require human review.
func glossaryEcho(text, context string) bool {
	parts := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(",;，、\n", r) })
	}
	spoken, terms := parts(text), parts(context)
	// A full recitation may come back without the prompt's separators.
	if len(terms) >= 3 {
		normalize := func(s string) string {
			return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
				return unicode.IsSpace(r) || unicode.IsPunct(r)
			}), " ")
		}
		if strings.EqualFold(normalize(text), normalize(context)) {
			return true
		}
	}
	if len(spoken) < 2 || (len(spoken) < 3 && len(spoken) != len(terms)) {
		return false
	}
	for i := 0; i+len(spoken) <= len(terms); i++ {
		match := true
		for j, s := range spoken {
			if !strings.EqualFold(strings.Trim(s, " \t\r.!?"), strings.Trim(terms[i+j], " \t\r.!?")) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
