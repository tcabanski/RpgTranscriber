package transcribe

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rpg-transcriber/internal/model"
)

const qwenTestPrompt = "Aster, Sable, Moon Gate"

func qwenTestWAV(duration time.Duration, amplitude int16) []byte {
	var wav bytes.Buffer
	samples := int(duration * 16000 / time.Second)
	wav.WriteString("RIFF")
	binary.Write(&wav, binary.LittleEndian, uint32(36+2*samples))
	wav.WriteString("WAVEfmt ")
	binary.Write(&wav, binary.LittleEndian, []uint16{16, 0, 1, 1, 16000, 0, 32000, 0, 2, 16})
	wav.WriteString("data")
	binary.Write(&wav, binary.LittleEndian, uint32(2*samples))
	for i := 0; i < samples; i++ {
		binary.Write(&wav, binary.LittleEndian, amplitude)
		amplitude = -amplitude
	}
	return wav.Bytes()
}

func TestQwenSelectiveSafeguards(t *testing.T) {
	const lore = "Aster summoned Sable through the Moon Gate and destroyed the kingdom."
	const fast = "I think we should go back there and get the others."
	const extreme = "I think we should go back there and get the others before they close the gate."
	const glossary = "Áster Vale, Bérin Dusk, Cael’s Moon Gate, Neri Ash Ford"
	const reordered = "BÉRIN DUSK; Áster Vale, Cael's Moon Gate — Neri Ash Ford"
	chant := strings.TrimSpace(strings.Repeat("Hear me now! ", 8))
	const duration = 900 * time.Millisecond
	for _, tc := range []struct {
		name, primary, alternate, reason, decision string
		prompt                                     string
		amplitude                                  int16
		clipDuration                               time.Duration
		noPrompt, malformed, retry                 bool
	}{
		{name: "token loop with tail", primary: strings.Repeat("no, ", 20) + "Wait, I have an idea.", alternate: "Wait, I have an idea.", reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "moderate token loop with tail", primary: strings.Repeat("no, ", 20) + "Wait, I have an idea.", alternate: "Wait, I have an idea.", reason: "repeated_text", decision: "advisory", amplitude: 3000, clipDuration: 2 * time.Second, retry: true},
		{name: "token loop with short tail", primary: strings.Repeat("no, ", 20) + "Wait here.", reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "unspaced loop with surrounding speech", primary: "Wait, " + strings.Repeat("ha", 2000) + " I agree.", alternate: "Wait, I agree.", reason: "repeated_text", decision: "advisory", amplitude: 3000, retry: true},
		{name: "unspaced laughter runaway", primary: strings.Repeat("ha", 2000), reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "spaced laughter runaway", primary: strings.Repeat("ha ", 2000), reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "phrase loop", primary: strings.Repeat("Roll for initiative! ", 10), alternate: "Roll for initiative!", reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "spoken chant", primary: chant, alternate: chant, reason: "repeated_text", decision: "advisory", amplitude: 1300, clipDuration: 3536 * time.Millisecond, retry: true},
		{name: "impossibly dense chant", primary: chant, alternate: chant, reason: "repeated_text", decision: "quarantine", amplitude: 1300, retry: true},
		{name: "character dense chant", primary: strings.Repeat("Bring forth thunder! ", 8), reason: "repeated_text", decision: "quarantine", amplitude: 1300, clipDuration: 3536 * time.Millisecond, retry: true},
		{name: "quiet chant", primary: chant, alternate: chant, reason: "repeated_text", decision: "quarantine", amplitude: 50, clipDuration: 3536 * time.Millisecond, retry: true},
		{name: "long chant", primary: strings.Repeat("Hear me now! ", 12), reason: "repeated_text", decision: "quarantine", amplitude: 1300, clipDuration: 6 * time.Second, retry: true},
		{name: "short compact runaway", primary: strings.Repeat("ha", 24), reason: "repeated_text", decision: "quarantine", amplitude: 1300, clipDuration: 3536 * time.Millisecond, retry: true},
		{name: "unspaced loop", primary: strings.Repeat("MoonGate", 15), alternate: "", reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "punctuation loop", primary: strings.Repeat("!?", 20), reason: "repeated_text", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "no recursion", primary: strings.Repeat("Sable!", 15), alternate: strings.Repeat("Aster!", 15), reason: "repeated_text", decision: "quarantine", retry: true},
		{name: "no prompt", primary: strings.Repeat("go! ", 15), reason: "repeated_text", decision: "quarantine", noPrompt: true},
		{name: "dense quiet invented lore", primary: lore, alternate: "No, wait.", reason: "implausible_word_density,quiet_speech,glossary_seeded_speech", decision: "quarantine", amplitude: 50, retry: true},
		{name: "loud lore advisory", primary: lore, alternate: "No, wait.", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "seeded prose alone advisory", primary: "Aster gave Sable a key to freedom.", alternate: "I gave him a key.", reason: "glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "quiet seeded sentence advisory", primary: "Aster opened the Moon Gate.", alternate: "I opened the door.", reason: "quiet_speech,glossary_seeded_speech", decision: "advisory", amplitude: 50, retry: true},
		{name: "dense alone advisory", primary: fast, alternate: "", reason: "implausible_word_density", decision: "advisory", amplitude: 3000, retry: true},
		{name: "dense quiet without glossary advisory", primary: fast, alternate: "No.", reason: "implausible_word_density,quiet_speech", decision: "advisory", amplitude: 50, retry: true},
		{name: "quiet alone advisory", primary: "I think we should leave.", alternate: "We should stay.", reason: "quiet_speech", decision: "advisory", amplitude: 50, retry: true},
		{name: "malformed WAV not quiet", primary: lore, alternate: "No.", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", malformed: true, retry: true},
		{name: "glossary echo", primary: qwenTestPrompt, reason: "glossary_echo", decision: "suppress", amplitude: 50},
		{name: "reordered glossary", prompt: glossary, primary: reordered, reason: "glossary_echo", decision: "suppress", amplitude: 3000},
		{name: "near full glossary", prompt: glossary, primary: "Bérin Dusk Áster Vale Cael's Moon Gate Neri Ash", reason: "glossary_echo", decision: "suppress", amplitude: 3000},
		{name: "ninety percent both ways", prompt: glossary, primary: "Bérin\tDusk Áster Vale Cael’s Moon Gate Neri Ash Fell", reason: "glossary_echo", decision: "suppress", amplitude: 3000},
		{name: "echo beats extreme density", prompt: "Áster Vale North Keep, Bérin Dusk South Keep, Cael's Moon Gate West, Neri Ash Ford East", primary: "Bérin Dusk South Keep Áster Vale North Keep Neri Ash Ford East Cael's Moon Gate West", reason: "glossary_echo", decision: "suppress", clipDuration: 500 * time.Millisecond, amplitude: 50},
		{name: "plausible reordered list", prompt: glossary, primary: reordered, reason: "glossary_seeded_speech", decision: "advisory", clipDuration: 1250 * time.Millisecond, amplitude: 3000, retry: true},
		{name: "too little prompt coverage", prompt: glossary, primary: "Bérin Dusk Áster Vale Cael's Moon Gate Neri", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "negated list", prompt: glossary, primary: "Not " + reordered, reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "negated contraction", prompt: glossary, primary: "Wasn’t " + reordered, reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "mixed genuine sentence", prompt: glossary, primary: "Bérin Dusk and Áster Vale entered Cael's Moon Gate with Neri Ash Ford", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "name heavy narration", prompt: glossary, primary: "Bérin Dusk told Áster Vale to meet Neri Ash Ford", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "extra duplicate words", prompt: glossary, primary: reordered + " Vale Vale", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "missing duplicate words", prompt: glossary + ", Vale Vale", primary: reordered, reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "matched duplicate words", prompt: glossary + ", Vale Vale", primary: "Vale Vale " + reordered, reason: "glossary_echo", decision: "suppress", amplitude: 3000},
		{name: "whole words not substrings", prompt: glossary, primary: "Bérin Dusk Áster Vale Cael's Moon Gate Neri Ashton Fording", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "two terms", prompt: "Áster Vale North Keep, Bérin Dusk South Keep", primary: "Bérin Dusk South Keep Áster Vale North Keep", reason: "implausible_word_density,glossary_seeded_speech", decision: "advisory", amplitude: 3000, retry: true},
		{name: "seven words", prompt: "Áster Vale, Bérin Dusk, Cael's Moon Gate", primary: "Bérin Dusk Áster Vale Cael's Moon Gate", reason: "glossary_seeded_speech", decision: "advisory", clipDuration: 500 * time.Millisecond, amplitude: 3000, retry: true},
		{name: "eight words", prompt: "Áster Vale, Bérin Dusk, Cael's Moon Gate West", primary: "Bérin Dusk Áster Vale Cael's Moon Gate West", reason: "glossary_echo", decision: "suppress", amplitude: 3000},
		{name: "no prompt reordered names", primary: reordered, reason: "implausible_word_density", decision: "advisory", amplitude: 3000, noPrompt: true},
		{name: "extreme loud", primary: extreme, alternate: "Wait here.", reason: "implausible_word_density", decision: "quarantine", amplitude: 3000, retry: true},
		{name: "extreme no prompt", primary: extreme, reason: "implausible_word_density", decision: "quarantine", amplitude: 3000, noPrompt: true},
		{name: "extreme unknown level", primary: extreme, alternate: "Wait here.", reason: "implausible_word_density", decision: "quarantine", malformed: true, retry: true},
		{name: "extreme quiet without names", primary: extreme, alternate: "Wait here.", reason: "implausible_word_density,quiet_speech", decision: "quarantine", amplitude: 50, retry: true},
		{name: "exactly sixteen words per second", primary: extreme, reason: "implausible_word_density", decision: "advisory", clipDuration: time.Second, amplitude: 3000, retry: true},
		{name: "fewer than sixteen words", primary: strings.TrimPrefix(extreme, "I "), reason: "implausible_word_density", decision: "advisory", clipDuration: 500 * time.Millisecond, amplitude: 3000, retry: true},
		{name: "unexpected script", primary: "你好", reason: "unexpected_script", decision: "advisory", amplitude: 50},
		{name: "empty", reason: "empty_speech", decision: "advisory"},
		{name: "yes", primary: "Yes.", decision: "advisory", amplitude: 50},
		{name: "no", primary: "No!", decision: "advisory"},
		{name: "emphasis", primary: "No, no, no! Stop!", decision: "advisory", amplitude: 3000},
		{name: "seven repeated words in dialogue", primary: "That is very very very very very very very strange indeed.", decision: "advisory", amplitude: 3000, clipDuration: 3 * time.Second},
		{name: "dense seven repeated words", primary: "That is very very very very very very very strange indeed.", reason: "implausible_word_density", decision: "advisory", amplitude: 3000, retry: true},
		{name: "ordinary names", primary: "Aster, meet Sable.", decision: "advisory", amplitude: 3000},
		{name: "ordinary accented speech", primary: "Voilà, déjà vu.", decision: "advisory", amplitude: 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duration := duration
			if tc.clipDuration > 0 {
				duration = tc.clipDuration
			}
			wav := qwenTestWAV(duration, tc.amplitude)
			if tc.malformed {
				wav = wav[:len(wav)-1]
			}
			prompt := qwenTestPrompt
			if tc.prompt != "" {
				prompt = tc.prompt
			}
			if tc.noPrompt {
				prompt = ""
			}
			primary, _ := json.Marshal(map[string]string{"text": tc.primary})
			alternate, _ := json.Marshal(map[string]string{"text": tc.alternate})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" {
					t.Error("unexpected route")
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					return
				}
				defer r.MultipartForm.RemoveAll()
				_, present := r.MultipartForm.Value["prompt"]
				if n == 1 && prompt != "" {
					if r.FormValue("prompt") != prompt {
						t.Error("missing primary prompt")
					}
				} else if present {
					t.Error("unprompted request contains prompt")
				}
				f, h, err := r.FormFile("file")
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				data, err := io.ReadAll(f)
				if err != nil || !bytes.Equal(data, wav) || h.Filename != "clip.wav" || r.FormValue("response_format") != "json" {
					t.Error("unexpected request audio or metadata")
				}
				if n == 1 {
					w.Write(primary)
				} else {
					w.Write(alternate)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			path := filepath.Join(dir, "synthetic.wav")
			if err := os.WriteFile(path, wav, 0600); err != nil {
				t.Fatal(err)
			}
			// Deliberately contradictory metadata: only posted PCM determines RMS.
			quiet := tc.amplitude > 184
			in := AudioInput{Path: path, Duration: duration, Speaker: "PC", Start: 3 * time.Second, Level: &model.AudioLevel{Quiet: &quiet}}
			var review ReviewEvidence
			q := LocalASR{Endpoint: server.URL, Context: prompt}
			got, err := q.Transcribe(context.Background(), in, Options{OutputDir: dir, Review: &review})
			if err != nil {
				t.Fatal(err)
			}
			wantCalls := int32(1)
			if tc.retry {
				wantCalls++
			}
			if calls.Load() != wantCalls || review.Primary != strings.TrimSpace(tc.primary) || review.Alternate != tc.alternate || review.ReviewReason != tc.reason {
				t.Fatalf("calls=%d evidence=%+v", calls.Load(), review)
			}
			if tc.decision == "suppress" || tc.primary == "" {
				if len(got) != 0 {
					t.Fatalf("expected no segments: %+v", got)
				}
			} else {
				want := strings.TrimSpace(tc.primary)
				if tc.decision == "quarantine" {
					want = "[unclear]"
				}
				if len(got) != 1 || got[0] != (model.Segment{Speaker: "PC", End: duration, Text: want}) {
					t.Fatalf("segments=%+v", got)
				}
			}
			for name, want := range map[string][]byte{"qwen-asr-response.json": primary, "qwen-asr-unprompted-response.json": alternate} {
				path := filepath.Join(dir, name)
				data, err := os.ReadFile(path)
				if name == "qwen-asr-unprompted-response.json" && !tc.retry {
					if !os.IsNotExist(err) {
						t.Fatalf("unexpected alternate: %v", err)
					}
					continue
				}
				if err != nil || !bytes.Equal(data, want) {
					t.Fatalf("raw %s: %v", name, err)
				}
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("raw not private: %v", err)
				}
			}
			var audit struct {
				Primary, Alternate, Decision string
				Reason                       string   `json:"review_reason"`
				Attempted                    bool     `json:"unprompted_attempted"`
				RMS                          *float64 `json:"wav_rms"`
				Review                       bool
			}
			data, err := os.ReadFile(filepath.Join(dir, "qwen-review.json"))
			if err != nil || json.Unmarshal(data, &audit) != nil || audit.Primary != review.Primary || audit.Alternate != review.Alternate || audit.Decision != tc.decision || audit.Reason != tc.reason || audit.Attempted != tc.retry || audit.Review != (tc.reason != "") {
				t.Fatalf("audit: %s (%v)", data, err)
			}
			if tc.malformed && audit.RMS != nil || !tc.malformed && (audit.RMS == nil || *audit.RMS != float64(tc.amplitude)) {
				t.Fatalf("incorrect RMS: %s", data)
			}
		})
	}
}

func TestQwenAlternateErrorsAndCleanup(t *testing.T) {
	for _, mode := range []string{"status", "malformed", "oversize", "transport", "cancel", "deadline", "extreme status", "extreme malformed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls atomic.Int32
			primary := `{"text":"I think we should go back there and get the others."}`
			if strings.HasPrefix(mode, "extreme ") {
				primary = `{"text":"I think we should go back there and get the others before they close the gate now."}`
				mode = strings.TrimPrefix(mode, "extreme ")
			}
			const private = "PRIVATE-RESPONSE"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1, 3:
					fmt.Fprint(w, primary)
				case 2:
					_, _ = io.Copy(io.Discard, r.Body)
					switch mode {
					case "status":
						w.WriteHeader(503)
						fmt.Fprint(w, private)
					case "malformed":
						fmt.Fprint(w, private)
					case "oversize":
						fmt.Fprint(w, strings.Repeat("x", localASRMaxResponseBytes+1))
					case "transport":
						panic(http.ErrAbortHandler)
					case "cancel":
						cancel()
						<-r.Context().Done()
					case "deadline":
						<-r.Context().Done()
					}
				case 4:
					fmt.Fprint(w, `{"text":"alternate"}`)
				default:
					fmt.Fprint(w, `{"text":"Yes."}`)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			path := filepath.Join(dir, "synthetic.wav")
			if err := os.WriteFile(path, qwenTestWAV(time.Second, 3000), 0600); err != nil {
				t.Fatal(err)
			}
			q := LocalASR{Endpoint: server.URL, Context: qwenTestPrompt}
			in := AudioInput{Path: path, Duration: time.Second}
			review := ReviewEvidence{Primary: "stale", Alternate: "stale"}
			opts := Options{OutputDir: dir, Review: &review}
			for _, name := range []string{"qwen-asr-response.json", "qwen-asr-unprompted-response.json", "qwen-review.json"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("stale"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 300*time.Millisecond)
				defer stop()
			}
			got, err := q.Transcribe(ctx, in, opts)
			if err == nil || len(got) != 0 || review != (ReviewEvidence{}) || calls.Load() != 2 || strings.Contains(err.Error(), private) || strings.Contains(err.Error(), path) || strings.Contains(err.Error(), qwenTestPrompt) {
				t.Fatalf("unsafe or missing error: %v, calls=%d, review=%+v", err, calls.Load(), review)
			}
			var status HTTPStatusError
			if mode == "status" && (!errors.As(err, &status) || status.StatusCode != 503) || mode == "cancel" && !errors.Is(err, context.Canceled) || mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lost error semantics: %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "qwen-asr-response.json")); err != nil || string(data) != primary {
				t.Fatalf("primary raw not preserved: %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "qwen-asr-unprompted-response.json")); mode == "status" || mode == "malformed" {
				if err != nil || string(data) != private {
					t.Fatalf("alternate raw not preserved: %v", err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("stale/oversize alternate: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "qwen-review.json")); !os.IsNotExist(err) {
				t.Fatalf("stale review: %v", err)
			}
			if _, err := q.Transcribe(context.Background(), in, opts); err != nil || review.Alternate != "alternate" {
				t.Fatalf("successful retry: %v, %+v", err, review)
			}
			if _, err := q.Transcribe(context.Background(), in, opts); err != nil || review.Primary != "Yes." || review.Alternate != "" || review.ReviewReason != "" {
				t.Fatalf("clean retry: %v, %+v", err, review)
			}
			if calls.Load() != 5 {
				t.Fatalf("calls=%d", calls.Load())
			}
			if _, err := os.Stat(filepath.Join(dir, "qwen-asr-unprompted-response.json")); !os.IsNotExist(err) {
				t.Fatalf("stale alternate: %v", err)
			}
		})
	}
}

func TestQwenWAVRMS(t *testing.T) {
	wav := qwenTestWAV(time.Second, 0)
	// One full-scale spike among 16000 otherwise silent samples. RMS is
	// about 259, not the peak or the signed mean.
	binary.LittleEndian.PutUint16(wav[44:], 32767)
	want := 32767 / math.Sqrt(16000)
	// Add an odd-sized metadata chunk and its RIFF padding.
	wav = append(append(append([]byte{}, wav[:36]...), []byte("JUNK\x01\x00\x00\x00x\x00")...), wav[36:]...)
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	if rms := qwenWAVRMS(wav); rms == nil || *rms < want-0.01 || *rms > want+0.01 {
		t.Fatalf("incorrect mixed PCM RMS: %v", rms)
	}
	if rms := qwenWAVRMS(wav[:len(wav)-1]); rms != nil {
		t.Fatal("truncated PCM gave RMS evidence")
	}
}

func TestQwenProbeDoesNotRetrySuspiciousText(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		json.NewEncoder(w).Encode(map[string]string{"text": strings.Repeat("Aster!", 20)})
	}))
	defer server.Close()
	q := LocalASR{Endpoint: server.URL, Context: qwenTestPrompt}
	if err := q.Probe(context.Background()); err != nil || calls.Load() != 1 {
		t.Fatalf("probe: %v, calls=%d", err, calls.Load())
	}
}
