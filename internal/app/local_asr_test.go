package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/glossary"
	"rpg-transcriber/internal/model"
)

func TestQwenSessionFlow(t *testing.T) {
	dir := t.TempDir()
	campDir := filepath.Join(dir, "campaigns", "1 Monday - Synthetic")
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(campDir, "Cast.md"), "# Aster\nDiscord: aster\n", 0600)
	write(filepath.Join(campDir, "Glossary.md"), "# Pinned\nSable\n# Glossary\nMoon Gate\n", 0600)
	write(filepath.Join(campDir, "Prep Notes", "Session 2 prep notes.md"), "# Strong Start\nMoon Gate\n", 0600)
	probe := filepath.Join(dir, "probe")
	write(probe, "#!/bin/sh\nprintf '%s\\n' '{\"format\":{\"start_time\":\"0\",\"duration\":\"3\"}}'\n", 0700)
	zipPath := filepath.Join(dir, "audio.zip")
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	entry, err := zw.Create("aster.flac")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("synthetic")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	write(zipPath, zipped.String(), 0600)
	oldSpeechChunks := speechChunks
	t.Cleanup(func() { speechChunks = oldSpeechChunks })
	speechChunks = func(_ context.Context, _ config.Config, tr model.AudioTrack, _ string) ([]model.AudioChunk, error) {
		return []model.AudioChunk{
			{Path: tr.Path, Index: 1, Start: time.Second, Duration: time.Second},
			{Path: tr.Path, Index: 2, Start: 2 * time.Second, Duration: time.Second},
		}, nil
	}
	var calls [3]atomic.Int32
	var rejectProbe atomic.Bool
	var urls []string
	for i := range calls {
		worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(400)
				return
			}
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			file, header, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			file.Close()
			if r.FormValue("prompt") != "Aster, Sable, Moon Gate" || r.FormValue("response_format") != "json" || header.Filename != "clip.wav" || header.Size == 0 {
				t.Errorf("invalid transcription request: %+v, %+v", r.MultipartForm.Value, header)
			}
			call := calls[i].Add(1)
			switch {
			case i == 0 && rejectProbe.Load():
				fmt.Fprint(w, `{"segments":[]}`)
			case call <= 2:
				fmt.Fprint(w, `{"text":""}`)
			case call == 3 && i == 0:
				fmt.Fprint(w, `{"text":"language English<asr_text>Primary speech 漢"}`)
			default:
				fmt.Fprint(w, `{"text":""}`)
			}
		}))
		defer worker.Close()
		urls = append(urls, worker.URL)
	}
	cfgPath := filepath.Join(dir, "fixture.env")
	settings := fmt.Sprintf("OBSIDIAN_VAULT_PATH=%s\nCAMPAIGNS_DIR=campaigns\nWORK_DIR=work\nQWEN_ASR_URLS=%s\nFFMPEG_PATH=%s\nFFPROBE_PATH=%s\n", dir, strings.Join(urls, ","), probe, probe)
	write(cfgPath, settings, 0600)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	opt := GenerateOptions{ConfigPath: cfgPath, Campaign: "1 Synthetic", AudioZip: zipPath, OutSRT: filepath.Join(dir, "out.srt")}
	diag := DiagnoseOptions{ConfigPath: cfgPath, Campaign: opt.Campaign, AudioZip: zipPath}
	if Generate(ctx, &out, opt) != ExitInput || Diagnose(ctx, &out, diag) != ExitInput {
		t.Fatal("accepted Qwen without session")
	}
	opt.Session, diag.Session = 2, 2
	out.Reset()
	if err := GlossaryPreview(ctx, &out, cfgPath, opt.Campaign, 2, 0); err != nil {
		t.Fatal(err)
	}
	var preview glossary.SessionReport
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Rendered != "Aster, Sable, Moon Gate" || preview.Limit != 35 || len(preview.RenderOmitted) != 0 {
		t.Fatalf("preview: %+v", preview)
	}
	glossaryPath := filepath.Join(campDir, "Glossary.md")
	write(glossaryPath, "# Pinned\nSable\n"+strings.Repeat("X", 1025)+"\n", 0600)
	if err := GlossaryPreview(ctx, &out, cfgPath, opt.Campaign, 2, 35); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("mandatory omission: %v", err)
	}
	write(glossaryPath, "# Pinned\nSable\nNew Name\n# Glossary\nMoon Gate\n", 0600)
	if Diagnose(ctx, &out, diag) == 0 || Generate(ctx, &out, opt) == 0 {
		t.Fatal("accepted drift")
	}
	for i := range calls {
		if calls[i].Load() != 0 {
			t.Fatal("preview or drift contacted workers")
		}
	}
	write(glossaryPath, "# Pinned\nSable\n# Glossary\nMoon Gate\n", 0600)
	rejectProbe.Store(true)
	if code := Diagnose(ctx, &out, diag); code != ExitDependency {
		t.Fatalf("diagnose accepted wrong engine response: %d", code)
	}
	rejectProbe.Store(false)
	if code := Diagnose(ctx, &out, diag); code != 0 {
		t.Fatalf("diagnose %d: %s", code, &out)
	}
	for i := range calls {
		if calls[i].Load() != 2 {
			t.Fatalf("worker %d: expected two probes, got %d", i, calls[i].Load())
		}
	}
	// Keep inference ordering deterministic for the contextual review assertions.
	settings = strings.Replace(settings, strings.Join(urls, ","), urls[0], 1)
	var reviewCalls atomic.Int32
	reviewer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reviewCalls.Add(1)
		var req struct {
			Model    string              `json:"model"`
			Messages []contextualMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("invalid contextual request: %v", err)
			w.WriteHeader(400)
			return
		}
		switch req.Model {
		case "scan":
			reviewTestResponse(w, `{"hits":[],"checked":1}`)
		case "context":
			var batch contextualBatch
			if err := json.Unmarshal([]byte(req.Messages[1].Content), &batch); err != nil || len(batch.Turns) == 0 {
				t.Errorf("invalid context batch: %v", err)
			} else if turn := batch.Turns[0]; turn.ReviewReason != "unexpected_script" || turn.Alternate != "" {
				t.Errorf("incorrect Qwen evidence: %+v", turn)
			}
			reviewTestResponse(w, `[[1,"R"]]`)
		default:
			t.Error("unexpected contextual model")
			w.WriteHeader(400)
		}
	}))
	defer reviewer.Close()
	write(cfgPath, settings+fmt.Sprintf("CONTEXT_REVIEW_ENABLED=true\nCONTEXT_REVIEW_BASE_URL=%s\nCONTEXT_REVIEW_SCAN_MODEL=scan\nCONTEXT_REVIEW_MODEL=context\n", reviewer.URL), 0600)
	if code := Generate(ctx, &out, opt); code != 0 {
		t.Fatalf("generate %d: %s", code, &out)
	}
	if reviewCalls.Load() != 2 {
		t.Fatalf("expected two contextual calls, got %d", reviewCalls.Load())
	}
	if calls[0].Load() != 4 {
		t.Fatalf("expected two probes and two inference requests, got %d", calls[0].Load())
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	camp := model.Campaign{Path: campDir, DayNumber: 1, Title: "Synthetic"}
	for _, phase := range []string{"preview", "diagnose", "generate"} {
		got, ok, err := cache.ReadJSON[glossary.SessionReport](sessionReportPath(cfg, camp, 2, phase))
		if err != nil || !ok || !reflect.DeepEqual(got, preview) {
			t.Fatalf("%s report drift: %v %v", phase, ok, err)
		}
	}
	b, err := os.ReadFile(opt.OutSRT)
	if err != nil || !strings.Contains(string(b), "Aster: Primary speech 漢") || !strings.Contains(string(b), "00:00:01,000 --> 00:00:02,000") || strings.Contains(string(b), "<asr_text>") {
		t.Fatalf("SRT: %s %v", b, err)
	}
	paths, err := filepath.Glob(filepath.Join(cfg.WorkDir, "*", "transcription-review.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("review paths: %v %v", paths, err)
	}
	b, err = os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(b, &entries); err != nil || len(entries) != 2 {
		t.Fatalf("review: %s %v", b, err)
	}
	companion, ok, err := cache.ReadJSON[struct {
		Candidates []contextualCandidate `json:"candidates"`
	}](filepath.Join(filepath.Dir(paths[0]), "contextual-review.json"))
	if err != nil || !ok || len(companion.Candidates) != 2 || companion.Candidates[0].ReviewReason != "unexpected_script" || companion.Candidates[1].ReviewReason != "empty_speech" || companion.Candidates[1].Alternate != "" || companion.Candidates[1].Recommendation != "R" {
		t.Fatalf("contextual companion: %+v %v", companion, err)
	}
	for i, expected := range []map[string]any{
		{"speaker": "Aster", "primary": "Primary speech 漢", "alternate": "", "review_reason": "unexpected_script", "clip_start_ms": float64(1000), "decision": "advisory"},
		{"speaker": "Aster", "primary": "", "alternate": "", "review_reason": "empty_speech", "clip_start_ms": float64(2000), "decision": "advisory"},
	} {
		for k, want := range expected {
			if entries[i][k] != want {
				t.Fatalf("missing evidence %s: %s", k, b)
			}
		}
	}
}
