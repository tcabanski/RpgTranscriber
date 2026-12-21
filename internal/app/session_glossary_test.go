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
	"testing"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/glossary"
	"rpg-transcriber/internal/model"
)

func TestSessionPreviewAndPreflight(t *testing.T) {
	dir := t.TempDir()
	campDir := filepath.Join(dir, "campaigns", "1 Monday - Synthetic")
	if err := os.MkdirAll(campDir, 0700); err != nil {
		t.Fatal(err)
	}
	cast := filepath.Join(campDir, "Cast.md")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(cast, "# Aster\nDiscord: aster\n")
	cfgPath := filepath.Join(dir, "fixture.env")
	write(cfgPath, "OBSIDIAN_VAULT_PATH="+dir+"\nCAMPAIGNS_DIR=campaigns\nQWEN_ASR_URLS=http://127.0.0.1:8080\nWORK_DIR=work\n")
	var out bytes.Buffer
	if err := GlossaryPreview(context.Background(), &out, cfgPath, "1 Synthetic", 4, 35); err != nil {
		t.Fatal(err)
	}
	var preview glossary.SessionReport
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Selected) != 1 || preview.Selected[0] != "Aster" {
		t.Fatalf("preview: %s", out.String())
	}
	for _, path := range []string{filepath.Join(dir, "cache"), filepath.Join(campDir, "Glossary.md")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("preview wrote %s: %v", path, err)
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	camp := model.Campaign{Path: campDir, DayNumber: 1, Title: "Synthetic", CharactersPath: cast, GlossaryPath: filepath.Join(campDir, "Glossary.md")}
	report, err := prepareSessionGlossary(context.Background(), &out, cfg, camp, 4, 35)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(preview, report) {
		t.Fatal("preview and preflight differ")
	}
	path := sessionReportPath(cfg, camp, 4, "diagnose")
	if err := cache.WriteJSON(path, report); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareSessionGlossary(context.Background(), &out, cfg, camp, 4, 35); err != nil {
		t.Fatal(err)
	}
	changed := report
	changed.Rendered += " changed"
	if err := checkSessionPreflight(path, changed); err == nil {
		t.Fatal("changed prompt rendering accepted")
	}
	write(cast, "# Aster\nDiscord: aster\n# Birch\nDiscord: birch\n")
	if _, err := prepareSessionGlossary(context.Background(), &out, cfg, camp, 4, 35); err == nil || !strings.Contains(err.Error(), "session glossary drift") {
		t.Fatalf("expected stale report error, got %v", err)
	}
	if _, err := prepareSessionGlossary(context.Background(), &out, cfg, camp, 5, 35); err != nil {
		t.Fatalf("different session affected: %v", err)
	}
	if err := os.Remove(cast); err != nil {
		t.Fatal(err)
	}
	if err := GlossaryPreview(context.Background(), &out, cfgPath, "1 Synthetic", 4, 35); err == nil {
		t.Fatal("missing Cast accepted")
	}
	if _, err := os.Stat(cast); !os.IsNotExist(err) {
		t.Fatal("preview created Cast template")
	}
}

// Exercise the production app and scheduler with synthetic audio, probe and HTTP responses.
func TestSessionPromptReachesQwen(t *testing.T) {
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
	write(filepath.Join(campDir, "Cast.md"), "# Aster\nDiscord: aster\n## Familiars\n- Pip\n", 0600)
	write(filepath.Join(campDir, "Glossary.md"), "# Pinned\nSable\n# Glossary\nMoon Gate\nFuture\n", 0600)
	write(filepath.Join(campDir, "Session Notes", "0001 - First.md"), "Moon Gate", 0600)
	write(filepath.Join(campDir, "Session Notes", "0002 - Second.md"), "Future", 0600)
	probe := filepath.Join(dir, "probe")
	write(probe, "#!/bin/sh\nprintf '%s\\n' '{\"format\":{\"start_time\":\"0\",\"duration\":\"1\"}}'\n", 0700)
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
		return []model.AudioChunk{{Path: tr.Path, Index: 1, Duration: time.Second}}, nil
	}
	prompts := make(chan string, 8)
	reviewRequests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/review/v1/chat/completions" {
			var req struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			reviewRequests <- req.Model
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected credential")
			}
			switch req.Model {
			case "scan":
				fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"hits\":[1],\"checked\":1}"}}]}`)
			case "review":
				fmt.Fprint(w, `{"choices":[{"message":{"content":"[[1,\"K\"]]"}}]}`)
			case "blocking-model":
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
					t.Error("review request was not cancelled")
				}
			default:
				http.Error(w, "private provider body", 503)
			}
			return
		}
		if r.Method == http.MethodOptions {
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.FormValue("prompt") != "Aster, Pip, Sable, Moon Gate" {
			t.Error("wrong prompt")
		}
		if r.MultipartForm.File["file"][0].Size < 1000 {
			prompts <- r.FormValue("prompt")
		}
		fmt.Fprint(w, `{"text":"Synthetic speech"}`)
	}))
	defer server.Close()
	cfgPath := filepath.Join(dir, "fixture.env")
	write(cfgPath, fmt.Sprintf("OBSIDIAN_VAULT_PATH=%s\nCAMPAIGNS_DIR=campaigns\nWORK_DIR=work\nFFMPEG_PATH=%s\nFFPROBE_PATH=%s\nQWEN_ASR_URLS=%s\n", dir, probe, probe, server.URL), 0600)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	optDiagnose := DiagnoseOptions{ConfigPath: cfgPath, Campaign: "1 Synthetic", AudioZip: zipPath, Session: 2}
	failed := optDiagnose
	failed.AudioZip = filepath.Join(dir, "missing.zip")
	if code := Diagnose(ctx, &out, failed); code != ExitInput {
		t.Fatalf("missing audio diagnose: %d: %s", code, out.String())
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	camp := model.Campaign{Path: campDir, DayNumber: 1, Title: "Synthetic"}
	if _, err := os.Stat(sessionReportPath(cfg, camp, 2, "diagnose")); !os.IsNotExist(err) {
		t.Fatalf("failed diagnose wrote report: %v", err)
	}
	if code := Diagnose(ctx, &out, optDiagnose); code != 0 {
		t.Fatalf("diagnose: %d: %s", code, out.String())
	}
	preflight, ok, err := cache.ReadJSON[glossary.SessionReport](sessionReportPath(cfg, camp, 2, "diagnose"))
	if err != nil || !ok {
		t.Fatalf("diagnose report: %v, %v", ok, err)
	}
	want := "Aster, Pip, Sable, Moon Gate"
	if preflight.Rendered != want {
		t.Fatalf("preflight prompt: %q", preflight.Rendered)
	}
	opt := GenerateOptions{ConfigPath: cfgPath, Campaign: "1 Synthetic", AudioZip: zipPath, OutSRT: filepath.Join(dir, "out.srt"), Session: 2}
	if code := Generate(ctx, &out, opt); code != 0 {
		t.Fatalf("generate: %d: %s", code, out.String())
	}
	if srt, err := os.ReadFile(opt.OutSRT); err != nil || !strings.Contains(string(srt), "Aster: Synthetic speech") {
		t.Fatalf("speaker output: %s, %v", srt, err)
	}
	select {
	case got := <-prompts:
		if got != want {
			t.Fatalf("Qwen prompt: %q, want %q", got, want)
		}
	default:
		t.Fatal("no Qwen request")
	}
	report, ok, err := cache.ReadJSON[glossary.SessionReport](sessionReportPath(cfg, camp, 2, "generate"))
	if err != nil || !ok || !reflect.DeepEqual(report, preflight) {
		t.Fatalf("generate report: %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(err) {
		t.Fatalf("session used legacy cache: %v", err)
	}
	if len(reviewRequests) != 0 {
		t.Fatal("disabled review contacted provider")
	}
	baseConfig, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf("\nCONTEXT_REVIEW_ENABLED=true\nCONTEXT_REVIEW_BASE_URL=%s/review/v1\nCONTEXT_REVIEW_SCAN_MODEL=scan\nCONTEXT_REVIEW_MODEL=review\n", server.URL)
	write(cfgPath, string(baseConfig)+settings, 0600)
	baselineSRT, err := os.ReadFile(opt.OutSRT)
	if err != nil {
		t.Fatal(err)
	}
	baselineNotes, err := os.ReadFile(filepath.Join(dir, "out.notes-transcript.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{false, true} {
		// Use separate work roots, since run IDs have second-level precision.
		settingsForRun := strings.Replace(string(baseConfig), "WORK_DIR=work", fmt.Sprintf("WORK_DIR=review-%t", fail), 1) + settings
		if fail {
			settingsForRun += "CONTEXT_REVIEW_MODEL=failing-model\n"
		}
		write(cfgPath, settingsForRun, 0600)
		out.Reset()
		wantCode := 0
		if fail {
			wantCode = ExitDependency
		}
		if code := Generate(ctx, &out, opt); code != wantCode {
			t.Fatalf("review fail=%t: %d: %s", fail, code, &out)
		}
		if len(reviewRequests) != 2 {
			t.Fatalf("review request count: %d", len(reviewRequests))
		}
		<-reviewRequests
		<-reviewRequests
		<-prompts
		for path, baseline := range map[string][]byte{opt.OutSRT: baselineSRT, filepath.Join(dir, "out.notes-transcript.md"): baselineNotes} {
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, baseline) {
				t.Fatalf("changed baseline: %s: %v", path, err)
			}
		}
		reviewPaths, _ := filepath.Glob(filepath.Join(dir, fmt.Sprintf("review-%t", fail), "*", "transcription-review.json"))
		if len(reviewPaths) != 1 {
			t.Fatalf("review evidence missing: %v", reviewPaths)
		}
		if b, err := os.ReadFile(reviewPaths[0]); err != nil || strings.TrimSpace(string(b)) != "[]" {
			t.Fatalf("review evidence: %s: %v", b, err)
		}
		companion := filepath.Join(filepath.Dir(reviewPaths[0]), "contextual-review.json")
		if _, err := os.Stat(companion); fail && !os.IsNotExist(err) || !fail && err != nil {
			t.Fatalf("companion fail=%t: %v", fail, err)
		}
		if fail && strings.Contains(out.String(), "private provider body") || !fail && !strings.Contains(out.String(), companion) {
			t.Fatalf("review output: %s", &out)
		}
		wantPhase := "completed"
		if fail {
			wantPhase = "failed"
		}
		if progress, ok, err := cache.ReadJSON[progressSnapshot](filepath.Join(dir, "transcription-progress.json")); err != nil || !ok || progress.Phase != wantPhase || progress.FinishedAt == nil || !progress.OutputsWritten || progress.ExitCode == nil || *progress.ExitCode != wantCode {
			t.Fatalf("progress fail=%t: %+v: %v", fail, progress, err)
		}
	}
	for _, reason := range []string{"interrupt", "stop file", "cancelled"} {
		work := "review-stop-" + strings.ReplaceAll(reason, " ", "-")
		write(cfgPath, strings.Replace(string(baseConfig), "WORK_DIR=work", "WORK_DIR="+work, 1)+settings+"CONTEXT_REVIEW_MODEL=blocking-model\n", 0600)
		out.Reset()
		reviewCtx, cancelReview := context.WithTimeout(context.Background(), 5*time.Second)
		stop := make(chan struct{})
		stoppingOpt := opt
		stoppingOpt.Stop = stop
		result := make(chan int, 1)
		done := make(chan struct{})
		urlReady := make(chan string, 1)
		go func() {
			defer close(done)
			result <- Generate(reviewCtx, progressOutput{Buffer: &out, URL: urlReady}, stoppingOpt)
		}()
		defer func() { cancelReview(); <-done }()
		var dashboard string
		select {
		case dashboard = <-urlReady:
		case <-reviewCtx.Done():
			t.Fatal("missing dashboard URL")
		}
		progressPath := filepath.Join(dir, "transcription-progress.json")
		for _, wantModel := range []string{"scan", "blocking-model"} {
			select {
			case model := <-reviewRequests:
				if model != wantModel {
					t.Fatalf("review request: got %q, want %q", model, wantModel)
				}
			case <-reviewCtx.Done():
				t.Fatalf("missing review request: %s", wantModel)
			}
		}
		if _, err := os.Stat(progressPath); !os.IsNotExist(err) {
			cancelReview()
			t.Fatalf("receipt exists during review: %v", err)
		}
		res, err := (&http.Client{Timeout: time.Second}).Get(dashboard + "/api/progress")
		if err != nil {
			t.Fatal(err)
		}
		var live progressSnapshot
		err = json.NewDecoder(res.Body).Decode(&live)
		res.Body.Close()
		if err != nil || live.Phase != "contextual review" || !live.OutputsWritten || live.FinishedAt != nil || live.CompletedChunks != live.KnownChunks || !live.TotalsKnown {
			t.Fatalf("live review snapshot: %+v %v", live, err)
		}
		switch reason {
		case "interrupt":
			close(stop)
		case "stop file":
			if _, err := RequestStop(progressPath); err != nil {
				cancelReview()
				t.Fatal(err)
			}
		case "cancelled":
			cancelReview()
		}
		code := <-result
		cancelReview()
		if code != ExitStopped || !strings.Contains(out.String(), "Stopped: "+reason) {
			t.Fatalf("review stop %s: %d: %s", reason, code, &out)
		}
		<-prompts
		if progress, ok, err := cache.ReadJSON[progressSnapshot](progressPath); err != nil || !ok || progress.Phase != "stopped" || progress.StopReason != reason || !progress.OutputsWritten || progress.FinishedAt == nil || progress.ExitCode == nil || *progress.ExitCode != ExitStopped {
			t.Fatalf("progress after review stop: %+v: %v", progress, err)
		}
		if _, err := os.Stat(StopPath(progressPath)); !os.IsNotExist(err) {
			t.Fatalf("stop file not removed: %v", err)
		}
		if companions, _ := filepath.Glob(filepath.Join(dir, work, "*", "contextual-review.json")); len(companions) != 0 {
			t.Fatalf("stopped review wrote companions: %v", companions)
		}
		for path, baseline := range map[string][]byte{opt.OutSRT: baselineSRT, filepath.Join(dir, "out.notes-transcript.md"): baselineNotes} {
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, baseline) {
				t.Fatalf("changed baseline: %s: %v", path, err)
			}
		}
	}
	// A missing session must fail before any inference or review traffic.
	write(cfgPath, string(baseConfig)+settings, 0600)
	nonSession := opt
	nonSession.Session = 0
	if code := Generate(ctx, &out, nonSession); code != ExitInput || len(reviewRequests) != 0 || len(prompts) != 0 {
		t.Fatalf("non-session generate: %d: %s", code, &out)
	}
	write(cfgPath, string(baseConfig), 0600)
	// Even an edit that does not change selection must invalidate preflight.
	write(filepath.Join(campDir, "Session Notes", "0001 - First.md"), "Moon Gate again", 0600)
	if code := Generate(ctx, &out, opt); code != ExitInput || !strings.Contains(out.String(), "session glossary drift") {
		t.Fatalf("stale generate: %d: %s", code, out.String())
	}
	if len(prompts) != 0 {
		t.Fatal("stale generate sent a prompt")
	}
}
