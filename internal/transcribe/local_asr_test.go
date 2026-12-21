package transcribe

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
)

func TestLocalASRProbeAndRedirect(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:1")
	const contextText = "Synthetic Keep"
	var redirect atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		if len(r.MultipartForm.Value) != 2 || r.FormValue("prompt") != contextText || r.FormValue("response_format") != "json" || len(r.MultipartForm.File) != 1 {
			t.Errorf("invalid probe fields: %+v", r.MultipartForm.Value)
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		wav, err := io.ReadAll(file)
		if err != nil || header.Filename != "clip.wav" || len(wav) != 8044 || string(wav[:4]) != "RIFF" || string(wav[8:16]) != "WAVEfmt " || binary.LittleEndian.Uint16(wav[20:22]) != 1 || binary.LittleEndian.Uint16(wav[22:24]) != 1 || binary.LittleEndian.Uint32(wav[24:28]) != 16000 || binary.LittleEndian.Uint16(wav[34:36]) != 16 || string(wav[36:40]) != "data" || binary.LittleEndian.Uint32(wav[40:44]) != 8000 {
			t.Error("expected 250ms generated 16 kHz mono PCM WAV")
			return
		}
		for i := 0; i < 4000; i++ {
			phase := i % 40
			want := int16(-320 + 32*phase)
			if phase > 20 {
				want = int16(960 - 32*phase)
			}
			if got := int16(binary.LittleEndian.Uint16(wav[44+2*i:])); got != want {
				t.Errorf("probe sample %d = %d, want %d", i, got, want)
				break
			}
		}
		if redirect.Load() {
			w.Header().Set("Location", "/must-not-follow")
			w.WriteHeader(http.StatusTemporaryRedirect)
			fmt.Fprint(w, "SYNTHETIC-PRIVATE-DATA")
			return
		}
		fmt.Fprint(w, `{"text":""}`)
	}))
	defer server.Close()
	q := LocalASR{Endpoint: server.URL, Context: contextText}
	if err := q.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	redirect.Store(true)
	var status HTTPStatusError
	if err := q.Probe(context.Background()); !errors.As(err, &status) || status.StatusCode != 307 || strings.Contains(err.Error(), "SYNTHETIC-PRIVATE-DATA") {
		t.Fatalf("expected safe redirect error, got %v", err)
	}
	q.Endpoint = "http://example.test:80"
	if err := q.Probe(context.Background()); err == nil {
		t.Fatal("accepted non-loopback endpoint")
	}
}

func TestLocalASRMalformedHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 PRIVATE-RESPONSE\r\n\r\n")
		buf.Flush()
	}))
	defer server.Close()
	if err := (LocalASR{Endpoint: server.URL}).Probe(context.Background()); err == nil || strings.Contains(err.Error(), "PRIVATE-RESPONSE") {
		t.Fatalf("expected sanitized transport error, got %v", err)
	}
}

func TestLocalASRLimitsAndTiming(t *testing.T) {
	const duration = time.Second
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"clip", `{"text":"language English<asr_text> Oh, hello! "}`, true},
		{"silence", `{"text":""}`, true},
		{"absent", `{}`, false},
		{"trailing", `{"text":"hello"} {}`, false},
		{"null", `{"text":null}`, false},
		{"wrong type", `{"text":42}`, false},
		{"old worker", `{"segments":[{"start":0,"end":1,"text":"hello"}]}`, false},
		{"verbose", `{"text":"hello","segments":[]}`, false},
		{"engine", `{"engine":"cohere","text":"hello"}`, false},
		{"error", `{"error":{"message":"private"},"text":"hello"}`, false},
		{"chat", `{"choices":[{"message":{"content":"hello"}}]}`, false},
		{"invalid UTF8", "{\"text\":\"\xff\"}", false},
		{"oversize", strings.Repeat(" ", 1<<20) + `{"text":""}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := localASRSegments([]byte(tc.body), duration, "Original")
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, got %v", tc.valid, err)
			}
			if tc.name == "clip" && (len(got) != 1 || got[0].Start != 0 || got[0].End != duration || got[0].Speaker != "Original" || got[0].Text != "Oh, hello!") {
				t.Fatalf("unexpected segment: %+v", got)
			}
		})
	}
	q := LocalASR{Endpoint: "http://127.0.0.1:1"}
	in := AudioInput{Duration: duration}
	if _, err := q.infer(context.Background(), make([]byte, localASRMaxAudioBytes+1), in, Options{}); err == nil || !strings.Contains(err.Error(), "audio must") {
		t.Fatalf("expected audio limit error, got %v", err)
	}
	q.Context = strings.Repeat("X", config.LocalASRMaxContextBytes+1)
	if _, err := q.infer(context.Background(), []byte{1}, in, Options{}); err == nil || !strings.Contains(err.Error(), "invalid local-asr context") {
		t.Fatalf("expected context limit error, got %v", err)
	}
	in.Duration = (config.LocalASRMaxAudioSeconds + 1) * time.Second
	if _, err := q.Transcribe(context.Background(), in, Options{}); err == nil || !strings.Contains(err.Error(), "audio duration") {
		t.Fatalf("expected duration limit error, got %v", err)
	}
}

func TestLocalASRContextPrefix(t *testing.T) {
	q := LocalASR{Endpoint: "unreachable"}
	for _, tc := range []struct {
		terms []string
		kept  int
	}{
		{nil, 0},
		{[]string{"First", strings.Repeat("é", 508), "Third"}, 2},
		{[]string{strings.Repeat("é", 513), "Short"}, 0},
		{make([]string, 35), 32},
	} {
		if kept, err := q.FitContext(context.Background(), tc.terms); err != nil || kept != tc.kept {
			t.Fatalf("kept=%d, want %d, err=%v", kept, tc.kept, err)
		}
	}
	for _, term := range []string{"\xff", strings.Repeat("x", config.LocalASRMaxContextBytes+1)} {
		if _, err := q.FitContext(context.Background(), []string{term}); err == nil {
			t.Fatal("accepted invalid context")
		}
	}
}

func TestLocalASRReview(t *testing.T) {
	var response atomic.Value
	var status atomic.Int32
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, response.Load().(string))
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "audio.wav")
	if err := os.WriteFile(path, []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	q := LocalASR{Endpoint: server.URL, Context: "First, Second, Third"}
	in := AudioInput{Path: path, Duration: time.Second, Start: 7 * time.Second, Speaker: "PC"}
	var review ReviewEvidence
	opts := Options{OutputDir: dir, Review: &review}
	for _, tc := range []struct {
		body, reason, primary, alternate string
		count                            int
	}{
		{`{"text":"language Chinese<asr_text>你好"}`, "unexpected_script", "你好", "", 1},
		{`{"text":"language English<asr_text>First, Second, Third."}`, "glossary_echo", "First, Second, Third.", "", 0},
		{`{"text":"First Second Third"}`, "glossary_echo", "First Second Third", "", 0},
		{`{"text":"First, Second, Third went home."}`, "", "First, Second, Third went home.", "", 1},
		{`{"text":"language None"}`, "empty_speech", "", "", 0},
		{`{"text":"language English<asr_text>"}`, "empty_speech", "", "", 0},
		{`{"text":""}`, "empty_speech", "", "", 0},
		{`{"text":"primary"}`, "", "primary", "", 1},
	} {
		response.Store(tc.body)
		segments, err := q.Transcribe(context.Background(), in, opts)
		if err != nil || len(segments) != tc.count || review != (ReviewEvidence{Primary: tc.primary, Alternate: tc.alternate, ReviewReason: tc.reason}) {
			t.Fatalf("segments=%+v, review=%+v, err=%v", segments, review, err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "qwen-asr-response.json"))
		if err != nil || string(raw) != tc.body {
			t.Fatalf("raw=%s, err=%v", raw, err)
		}
		auditPath := filepath.Join(dir, "qwen-review.json")
		raw, err = os.ReadFile(auditPath)
		var audit struct {
			Speaker, Primary, Alternate, Decision string
			Reason                                string `json:"review_reason"`
			Start                                 int64  `json:"clip_start_ms"`
			Review                                bool
		}
		decision := "advisory"
		if tc.reason == "glossary_echo" {
			decision = "suppress"
		}
		if err != nil || json.Unmarshal(raw, &audit) != nil || audit.Speaker != "PC" || audit.Start != 7000 || audit.Reason != tc.reason || audit.Primary != tc.primary || audit.Alternate != tc.alternate || audit.Decision != decision || audit.Review != (tc.reason != "") {
			t.Fatalf("invalid audit: %s, err=%v", raw, err)
		}
		for _, name := range []string{"qwen-asr-response.json", "qwen-review.json"} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("want private %s: %v, %v", name, info, err)
			}
		}
	}
	response.Store(`{"segments":[],"review_reason":false}`)
	if _, err := q.Transcribe(context.Background(), in, opts); err == nil {
		t.Fatal("accepted malformed evidence")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "qwen-asr-response.json")); err != nil || string(raw) != response.Load() {
		t.Fatalf("invalid result not preserved: %s, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "qwen-review.json")); !os.IsNotExist(err) {
		t.Fatalf("invalid result left stale review: %v", err)
	}
	status.Store(http.StatusUnprocessableEntity)
	response.Store("SYNTHETIC-PRIVATE-DATA")
	var httpErr HTTPStatusError
	if _, err := q.Transcribe(context.Background(), in, opts); !errors.As(err, &httpErr) || httpErr.StatusCode != 422 || strings.Contains(err.Error(), "SYNTHETIC-PRIVATE-DATA") {
		t.Fatalf("expected safe HTTP error, got %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "qwen-asr-response.json")); err != nil || string(raw) != response.Load() {
		t.Fatalf("non-200 response not preserved: %s, %v", raw, err)
	}
	response.Store(strings.Repeat("x", localASRMaxResponseBytes+1))
	if _, err := q.Transcribe(context.Background(), in, opts); err == nil {
		t.Fatal("accepted oversized response")
	}
	if _, err := os.Stat(filepath.Join(dir, "qwen-asr-response.json")); !os.IsNotExist(err) {
		t.Fatalf("oversized response left raw file: %v", err)
	}
	status.Store(http.StatusOK)
	response.Store(`{"text":""}`)
	if _, err := q.Transcribe(context.Background(), in, opts); err != nil {
		t.Fatal(err)
	}
	q.Endpoint = "invalid"
	if _, err := q.Transcribe(context.Background(), in, opts); err == nil {
		t.Fatal("accepted invalid endpoint")
	}
	if _, err := os.Stat(filepath.Join(dir, "qwen-asr-response.json")); !os.IsNotExist(err) {
		t.Fatalf("request failure left stale raw response: %v", err)
	}
}

func TestLocalASRCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("worker request was not canceled")
		}
	}))
	defer server.Close()
	q := LocalASR{Endpoint: server.URL}
	if err := q.Probe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}
