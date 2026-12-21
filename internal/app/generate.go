package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rpg-transcriber/internal/audio"
	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/campaign"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/srt"
	"rpg-transcriber/internal/transcribe"
)

type GenerateOptions struct {
	ConfigPath, Campaign, AudioZip, OutSRT string
	ProgressAddr                           string
	Stop                                   <-chan struct{}
	Session, GlossaryLimit                 int
}

var speechChunks func(context.Context, config.Config, model.AudioTrack, string) ([]model.AudioChunk, error)
var streamSpeechChunks = audio.StreamSpeechChunks
var stopPollInterval = time.Second

type stoppedError struct{ reason string }

func (e stoppedError) Error() string { return "transcription stopped: " + e.reason }

const (
	endpointCooldownTriggerMultiplier = 2
	endpointCooldownMax               = 2 * time.Minute
)

var endpointCooldownProgression = []time.Duration{
	time.Second,
	3 * time.Second,
	5 * time.Second,
	10 * time.Second,
	15 * time.Second,
	30 * time.Second,
	time.Minute,
	90 * time.Second,
	2 * time.Minute,
}

type transcriptionWorker struct {
	Endpoint string
	Client   transcribe.Transcriber
}

func transcriptionWorkerEndpointKey(worker transcriptionWorker) string {
	return worker.Endpoint
}

type endpointCooldown struct {
	consecutiveFailures int
	nextStep            int
	until               time.Time
}

func (c *endpointCooldown) recordFailure(now, dispatchedAt time.Time, threshold int) (bool, time.Duration) {
	if threshold < 1 {
		threshold = 1
	}
	if now.Before(c.until) {
		return false, 0
	}
	if !dispatchedAt.IsZero() && dispatchedAt.Before(c.until) {
		return false, 0
	}
	c.consecutiveFailures++
	if c.consecutiveFailures < threshold {
		return false, 0
	}
	duration := endpointCooldownDuration(c.nextStep)
	c.until = now.Add(duration)
	c.consecutiveFailures = 0
	if c.nextStep < len(endpointCooldownProgression) {
		c.nextStep++
	}
	return true, duration
}

func endpointCooldownDuration(step int) time.Duration {
	if step < 0 {
		step = 0
	}
	if step >= len(endpointCooldownProgression) {
		return endpointCooldownMax
	}
	duration := endpointCooldownProgression[step]
	if duration > endpointCooldownMax {
		return endpointCooldownMax
	}
	return duration
}

func endpointCooldownFailureThreshold(cooldownKey string, workers []transcriptionWorker) int {
	workerCount := 0
	for _, worker := range workers {
		if transcriptionWorkerEndpointKey(worker) == cooldownKey {
			workerCount++
		}
	}
	if workerCount < 1 {
		workerCount = 1
	}
	return workerCount * endpointCooldownTriggerMultiplier
}

type schedulerTrace struct {
	start time.Time
	mu    sync.Mutex
	file  *os.File
	w     *bufio.Writer
}

func newSchedulerTrace(path string, start time.Time) (*schedulerTrace, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	t := &schedulerTrace{start: start, file: f, w: bufio.NewWriter(f)}
	if _, err := fmt.Fprintln(t.w, "at\telapsed_ms\tevent\tspeaker\tchunk\tchunk_ms\tworker\tprovider\tbusy\tactive\tpending\ttotal\tdone\tvad_done\tdetail"); err != nil {
		f.Close()
		return nil, err
	}
	return t, nil
}

func (t *schedulerTrace) event(event, speaker string, chunk int, chunkDuration time.Duration, worker int, provider string, busy, active, pending, total, done, vadDone int, detail string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = fmt.Fprintf(t.w, "%s\t%d\t%s\t%s\t%d\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", time.Now().Format(time.RFC3339Nano), time.Since(t.start).Milliseconds(), tsv(event), tsv(speaker), chunk, chunkDuration.Milliseconds(), worker, tsv(provider), busy, active, pending, total, done, vadDone, tsv(detail))
	_ = t.w.Flush()
}

func (t *schedulerTrace) close() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.w.Flush(); err != nil {
		t.file.Close()
		return err
	}
	return t.file.Close()
}

func Generate(ctx context.Context, out io.Writer, opt GenerateOptions) (code int) {
	if opt.OutSRT == "" {
		fmt.Fprintln(out, "--out-srt FILE is required")
		return ExitInput
	}
	progressPath := filepath.Join(filepath.Dir(opt.OutSRT), "transcription-progress.json")
	stopPath := StopPath(progressPath)
	if output := filepath.Clean(opt.OutSRT); output == progressPath || output == stopPath {
		fmt.Fprintln(out, "--out-srt must not use a reserved progress filename")
		return ExitInput
	}
	progressStarted := time.Now()
	live := newProgress(progressStarted)
	url, server, err := startProgress(opt.ProgressAddr, live)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	defer closeProgress(server)
	var stopReason string
	outputsWritten := false
	defer func() {
		if code != 0 && code != ExitStopped && ctx.Err() != nil {
			code, stopReason = ExitStopped, "cancelled"
		}
		final := live.finalSnapshot(code, stopReason, outputsWritten)
		if err := cache.WriteJSON(progressPath, final); err != nil {
			fmt.Fprintln(out, err)
			code = ExitInput
			final = live.finalSnapshot(code, "", outputsWritten)
		}
		live.update(func(s *progressSnapshot) { *s = final })
		_ = os.Remove(stopPath)
	}()
	for _, path := range []string{progressPath, stopPath} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			fmt.Fprintln(out, err)
			return ExitInput
		}
	}
	fmt.Fprintf(out, "Live progress: %s\nFinal progress receipt: %s (written on exit)\nStop: rpg-transcriber stop --progress %s (receipt need not exist)\n", url, progressPath, progressPath)
	if err := validateSessionOptions(opt.Session, opt.GlossaryLimit); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	cfg, err := config.Load(opt.ConfigPath)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	if opt.Session == 0 {
		fmt.Fprintln(out, "qwen3-asr requires --session")
		return ExitInput
	}
	var reviewTurns []contextualTurn
	var reviewTarget *[]contextualTurn
	if cfg.ContextReviewEnabled {
		reviewTarget = &reviewTurns
	}
	camp, err := campaign.Match(cfg, opt.Campaign)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	chars, err := campaign.ParseCharacters(camp.CharactersPath)
	if err == campaign.ErrCharactersTemplateCreated {
		fmt.Fprintln(out, err)
		return ExitCharacters
	} else if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	report, err := prepareSessionGlossary(ctx, out, cfg, camp, opt.Session, opt.GlossaryLimit)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	prompt, promptPath := report.Rendered, sessionReportPath(cfg, camp, opt.Session, "generate")
	if err := cache.WriteJSON(promptPath, report); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	workers := transcriptionWorkers(cfg, prompt)
	run := time.Now().UTC().Format("20060102T150405Z")
	tracePath := ""
	if cfg.TranscriptionTrace {
		tracePath = filepath.Join(cfg.WorkDir, run, "scheduler-trace.tsv")
	}
	tracks, warnings, err := audio.UnzipFLACForProgress(opt.AudioZip, filepath.Join(cfg.WorkDir, run, "audio"), chars)
	live.update(func(s *progressSnapshot) {
		for i, tr := range tracks {
			s.Speakers = append(s.Speakers, trackProgress(i, tr))
		}
		s.VADPending = len(tracks)
	})
	for _, w := range warnings {
		fmt.Fprintln(out, "warning:", w)
	}
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	tracks, err = audio.ProbeAll(ctx, cfg.FFprobePath, tracks)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitDependency
	}
	if err := audio.VerifyZeroStarts(tracks, cfg.FLACStartToleranceMS); err != nil {
		fmt.Fprintln(out, err)
		return ExitTimestamps
	}
	finishStopped := func(err error) int {
		var stopped stoppedError
		if !errors.As(err, &stopped) || stopped.reason == "" {
			stopped.reason = "cancelled"
		}
		stopReason = stopped.reason
		fmt.Fprintf(out, "Stopped: %s\nProgress: %s\n", stopped.reason, progressPath)
		if tracePath != "" {
			fmt.Fprintf(out, "Trace: %s\n", tracePath)
		}
		return ExitStopped
	}
	segs, err := transcribeTracksLive(ctx, cfg, workers, run, tracks, live, stopPath, opt.Stop, progressStarted, reviewTarget)
	if err != nil {
		var stopped stoppedError
		if errors.As(err, &stopped) || errors.Is(err, context.Canceled) {
			return finishStopped(err)
		}
		fmt.Fprintln(out, err)
		return ExitDependency
	}
	live.phase("writing outputs")
	reviewPath := filepath.Join(cfg.WorkDir, run, "transcription-review.json")
	if err := writeSessionReview(filepath.Dir(reviewPath)); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	if err := srt.Write(opt.OutSRT, segs); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	notesTranscriptPath := strings.TrimSuffix(opt.OutSRT, filepath.Ext(opt.OutSRT)) + ".notes-transcript.md"
	if err := srt.WriteNotesTranscript(notesTranscriptPath, segs); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	outputsWritten = true
	live.update(func(s *progressSnapshot) { s.OutputsWritten = true })
	fmt.Fprintf(out, "SRT: %s\nNotes transcript: %s\nProgress: %s\n", opt.OutSRT, notesTranscriptPath, progressPath)
	if tracePath != "" {
		fmt.Fprintf(out, "Trace: %s\n", tracePath)
	}
	fmt.Fprintf(out, "Session glossary: %s\nTranscription review: %s\n", promptPath, reviewPath)
	if reviewTarget != nil {
		live.phase("contextual review")
		// Transcription outputs are already safe. A failed review is not a successful generate.
		reviewCtx, cancel := context.WithCancelCause(ctx)
		reviewWatcherExited := make(chan struct{})
		defer func() {
			cancel(nil)
			<-reviewWatcherExited
		}()
		select {
		case <-opt.Stop:
			cancel(stoppedError{reason: "interrupt"})
		default:
		}
		if _, err := os.Stat(stopPath); err == nil {
			cancel(stoppedError{reason: "stop file"})
		}
		pollInterval := stopPollInterval
		go func() {
			defer close(reviewWatcherExited)
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-reviewCtx.Done():
					return
				case <-opt.Stop:
					cancel(stoppedError{reason: "interrupt"})
					return
				case <-ticker.C:
					if _, err := os.Stat(stopPath); err == nil {
						cancel(stoppedError{reason: "stop file"})
						return
					}
				}
			}
		}()
		path := filepath.Join(filepath.Dir(reviewPath), "contextual-review.json")
		if err := writeContextualReview(reviewCtx, cfg, path, reviewTurns); err != nil {
			if cause := context.Cause(reviewCtx); cause != nil {
				return finishStopped(cause)
			}
			fmt.Fprintln(out, err)
			return ExitDependency
		}
		fmt.Fprintf(out, "Contextual review: %s\n", path)
	}
	return 0
}

func StopPath(progressPath string) string {
	if progressPath == "" {
		return ""
	}
	ext := filepath.Ext(progressPath)
	if ext == "" {
		return progressPath + ".stop"
	}
	return strings.TrimSuffix(progressPath, ext) + ".stop"
}

func RequestStop(progressPath string) (string, error) {
	if progressPath == "" {
		return "", fmt.Errorf("--progress FILE is required")
	}
	stopPath := StopPath(progressPath)
	if err := os.MkdirAll(filepath.Dir(stopPath), 0o755); err != nil {
		return "", err
	}
	if err := cache.AtomicWrite(stopPath, []byte(time.Now().Format(time.RFC3339)+"\n")); err != nil {
		return "", err
	}
	return stopPath, nil
}

func transcriptionWorkers(cfg config.Config, prompt string) []transcriptionWorker {
	var workers []transcriptionWorker
	for _, endpoint := range cfg.LocalASRURLs {
		workers = append(workers, transcriptionWorker{Endpoint: endpoint, Client: transcribe.LocalASR{Endpoint: endpoint, Context: prompt}})
	}
	return workers
}

type transcriptionErrorLogEntry struct {
	At              time.Time
	Endpoint        string
	NextEndpoint    string
	Speaker         string
	Handle          string
	ChunkIndex      int
	ChunkPath       string
	Worker          int
	Attempt         int
	Status          string
	RawResponsePath string
	Err             string
}

func transcriptionErrorLogPath(cfg config.Config, run string) string {
	return filepath.Join(cfg.WorkDir, run, "transcription-errors.tsv")
}

func appendTranscriptionErrorLogEntry(path string, e transcriptionErrorLogEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_, statErr := os.Stat(path)
	writeHeader := os.IsNotExist(statErr)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if writeHeader {
		if _, err := fmt.Fprintln(f, "at\tendpoint\tprovider\tnext_endpoint\tworker\tstatus\tspeaker\thandle\tchunk_index\tattempt\traw_response\tchunk_path\terror"); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(f, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", e.At.Format(time.RFC3339Nano), tsv(e.Endpoint), config.QwenProvider, tsv(e.NextEndpoint), e.Worker, tsv(e.Status), tsv(e.Speaker), tsv(e.Handle), e.ChunkIndex, e.Attempt, tsv(e.RawResponsePath), tsv(e.ChunkPath), tsv(e.Err))
	return err
}

func tsv(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(s)
}

func retryableEndpointStatus(err error) bool {
	var statusErr transcribe.HTTPStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	switch statusErr.StatusCode {
	case 429, 502, 503, 504:
		return true
	default:
		return false
	}
}

func preserveTranscriptionErrorResponse(outputDir string, worker, attempt int) string {
	if outputDir == "" {
		return ""
	}
	const name = "qwen-asr-response.json"
	b, err := os.ReadFile(filepath.Join(outputDir, name))
	if err != nil {
		return ""
	}
	dst := filepath.Join(outputDir, fmt.Sprintf("error-worker-%03d-attempt-%03d-%s", worker, attempt, name))
	if err := cache.AtomicWrite(dst, b); err != nil {
		return ""
	}
	return dst
}

func trackProgress(i int, tr model.AudioTrack) speakerProgress {
	p := speakerProgress{ID: i + 1, Status: "queued speech detection", VADStatus: "queued speech detection", DurationSeconds: max(0, tr.Duration.Seconds())}
	p.Discord = tr.DiscordHandle
	if tr.CastMatched {
		p.CastName = tr.SpeakerName
	}
	return p
}

// ponytail: extrapolate a single aggregate rate; per-speaker density and
// backend latency models are unnecessary for a provisional estimate.
func provisionalETA(scanElapsed, transcriptionElapsed time.Duration, scanned, duration float64, known, completed int) *int64 {
	if scanElapsed < 2*time.Second || transcriptionElapsed < time.Second || duration <= 0 || scanned < duration*0.05 || known < 2 || completed < 2 {
		return nil
	}
	fraction := min(1, scanned/duration)
	detection := scanElapsed.Seconds() * (1 - fraction) / fraction
	transcription := transcriptionElapsed.Seconds() * (float64(known)/fraction - float64(completed)) / float64(completed)
	remaining := max(detection, transcription)
	if remaining <= 0 || remaining >= math.MaxInt64 {
		return nil
	}
	seconds := int64(math.Ceil(remaining))
	return &seconds
}

func transcribeTracksLive(ctx context.Context, cfg config.Config, workers []transcriptionWorker, run string, tracks []model.AudioTrack, live *progressState, stopPath string, stop <-chan struct{}, totalStarted time.Time, review *[]contextualTurn) ([]model.Segment, error) {
	type vadResult struct {
		index  int
		chunks []model.AudioChunk
		done   bool
		err    error
	}
	progresses := make([]speakerProgress, len(tracks))
	var audioDuration float64
	for i, tr := range tracks {
		progresses[i] = trackProgress(i, tr)
		audioDuration += progresses[i].DurationSeconds
	}
	if len(tracks) == 0 {
		select {
		case <-stop:
			return nil, stoppedError{reason: "interrupt"}
		default:
		}
		if _, err := os.Stat(stopPath); err == nil {
			return nil, stoppedError{reason: "stop file"}
		}
		live.update(func(s *progressSnapshot) {
			s.TotalsKnown = true
			s.Phase, s.ETAStatus, s.ETASeconds = "transcribing", "not available", nil
		})
		return nil, ctx.Err()
	}
	workerCount := len(workers)
	if workerCount < 1 {
		return nil, fmt.Errorf("at least one transcription worker is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	vadWorkers := cfg.VADConcurrency
	if vadWorkers < 1 {
		vadWorkers = min(runtime.GOMAXPROCS(0), 8)
	}
	if vadWorkers > len(tracks) {
		vadWorkers = len(tracks)
	}
	tracePath := ""
	var trace *schedulerTrace
	if cfg.TranscriptionTrace {
		tracePath = filepath.Join(cfg.WorkDir, run, "scheduler-trace.tsv")
		var err error
		trace, err = newSchedulerTrace(tracePath, totalStarted)
		if err != nil {
			return nil, err
		}
		defer trace.close()
		trace.event("start", "", 0, 0, -1, "", 0, len(workers), 0, 0, 0, 0, fmt.Sprintf("workers=%d vad_workers=%d", len(workers), vadWorkers))
	}
	workerStats := make([]workerProgress, len(workers))
	for i := range workers {
		workerStats[i] = workerProgress{ID: i + 1, Provider: config.QwenProvider, Status: "idle"}
	}
	var progressMu sync.Mutex
	emptyChunks, glossaryEchoes := 0, 0
	var cooldownMu sync.Mutex
	var transcriptionStarted time.Time
	scanStarted := time.Now()
	scannedNS := make([]atomic.Int64, len(tracks))
	finished := false
	var etaBaselineTime time.Time
	etaBaselineDone := 0
	vadCompleted := 0
	stopping := false
	stopReason := "stop requested"
	var stopDrainIdleSince time.Time
	endpointCooldowns := map[string]*endpointCooldown{}
	endpointCooldownRemaining := func(cooldownKey string, now time.Time) time.Duration {
		cooldownMu.Lock()
		defer cooldownMu.Unlock()
		cooldown := endpointCooldowns[cooldownKey]
		if cooldown == nil || !now.Before(cooldown.until) {
			return 0
		}
		remaining := cooldown.until.Sub(now).Round(time.Second)
		if remaining <= 0 {
			remaining = time.Second
		}
		return remaining
	}
	writeProgress := func() {
		now := time.Now()
		s := progressSnapshot{Phase: "transcribing", StartedAt: totalStarted, TotalsKnown: true, VADConcurrency: vadWorkers, ETAStatus: "waiting for VAD"}
		s.EmptyChunks = emptyChunks
		s.GlossaryEchoes = glossaryEchoes
		s.Speakers = append([]speakerProgress{}, progresses...)
		s.Workers = append([]workerProgress{}, workerStats...)
		var scanned float64
		for i := range s.Speakers {
			p := &s.Speakers[i]
			p.ScannedSeconds = time.Duration(scannedNS[i].Load()).Seconds()
			scanned += p.ScannedSeconds
			s.KnownChunks += p.Total
			s.CompletedChunks += p.Current
			s.SkippedChunks += p.Skipped
			s.QueuedChunks += p.Queued
			s.BusyWorkers += p.InFlight
			if p.VADStatus != "done" {
				s.TotalsKnown = false
			}
			if p.VADStatus == "queued speech detection" || p.VADStatus == "detecting speech" {
				s.VADPending++
			}
			if p.VADStatus == "detecting speech" {
				s.VADRunning++
			}
		}
		for i := range s.Workers {
			w := &s.Workers[i]
			s.Retries += w.Retries
			s.Failures += w.Failures
			if remaining := endpointCooldownRemaining(transcriptionWorkerEndpointKey(workers[i]), now); remaining > 0 {
				w.CooldownSeconds = int64(remaining.Seconds())
				if w.Status != "busy" && w.Status != "disabled" {
					w.Status = "cooldown"
				}
			} else if w.Status == "cooldown" {
				w.Status = "idle"
			}
		}
		if s.TotalsKnown {
			s.ETAStatus = "calculating"
			if !etaBaselineTime.IsZero() && s.CompletedChunks > etaBaselineDone {
				seconds := max(1, int64(now.Sub(etaBaselineTime).Seconds()*float64(s.KnownChunks-s.CompletedChunks)/float64(s.CompletedChunks-etaBaselineDone)+0.5))
				s.ETASeconds = &seconds
			} else if !transcriptionStarted.IsZero() && s.CompletedChunks > 0 {
				seconds := max(1, int64(now.Sub(transcriptionStarted).Seconds()*float64(s.KnownChunks-s.CompletedChunks)/float64(s.CompletedChunks)+0.5))
				s.ETASeconds = &seconds
			}
			if s.ETASeconds != nil {
				s.ETAStatus = "estimated"
			}
		} else {
			s.Phase = "speech detection + transcription"
			if !transcriptionStarted.IsZero() {
				s.ETASeconds = provisionalETA(now.Sub(scanStarted), now.Sub(transcriptionStarted), scanned, audioDuration, s.KnownChunks, s.CompletedChunks)
				if s.ETASeconds != nil {
					s.ETAStatus = "provisional"
				}
			}
		}
		if finished || (s.TotalsKnown && s.CompletedChunks >= s.KnownChunks) {
			s.ETAStatus, s.ETASeconds = "not available", nil
		}
		if stopping {
			s.Phase, s.StopReason, s.ETAStatus, s.ETASeconds = "draining", stopReason, "not available", nil
			if !stopDrainIdleSince.IsZero() {
				s.DrainSeconds = max(0, int64(time.Until(stopDrainIdleSince.Add(time.Duration(cfg.StopDrainGraceSeconds)*time.Second)).Round(time.Second).Seconds()))
			}
		}
		live.update(func(value *progressSnapshot) { *value = s })
	}
	emit := func() {
		progressMu.Lock()
		defer progressMu.Unlock()
		writeProgress()
	}
	defer func() { finished = true; emit() }()
	vadCtx, cancelVAD := context.WithCancel(ctx)
	var joined sync.WaitGroup
	defer func() {
		cancelVAD()
		cancel()
		joined.Wait()
	}()
	vadSem := make(chan struct{}, vadWorkers)
	// Chunks and EOF share a FIFO so EOF cannot overtake that track's chunks.
	vadEvents := make(chan vadResult, vadWorkers*2)
	vadStarted := make(chan struct{}, 1)
	detectSpeech, streamSpeech := speechChunks, streamSpeechChunks
	measure := review != nil
	for i, tr := range tracks {
		joined.Add(1)
		go func(i int, tr model.AudioTrack) {
			defer joined.Done()
			result := vadResult{index: i, done: true}
			defer func() {
				select {
				case vadEvents <- result:
				case <-ctx.Done():
				}
			}()
			select {
			case vadSem <- struct{}{}:
				defer func() { <-vadSem }()
			case <-vadCtx.Done():
				result.err = vadCtx.Err()
				return
			}
			if result.err = vadCtx.Err(); result.err != nil {
				return
			}
			progressMu.Lock()
			progresses[i].Status = "detecting speech"
			progresses[i].VADStatus = "detecting speech"
			progressMu.Unlock()
			select {
			case vadStarted <- struct{}{}:
			default:
			}
			trace.event("vad_start", tr.SpeakerName, 0, 0, -1, "", -1, -1, -1, -1, -1, -1, "")
			count := 0
			scanned := func(pos time.Duration) {
				n := int64(max(0, min(pos, tr.Duration)))
				for old := scannedNS[i].Load(); n > old; old = scannedNS[i].Load() {
					if scannedNS[i].CompareAndSwap(old, n) {
						break
					}
				}
			}
			dir := filepath.Join(cfg.WorkDir, run, "chunks", tr.DiscordHandle)
			if detectSpeech != nil {
				result.chunks, result.err = detectSpeech(vadCtx, cfg, tr, dir)
				if result.err == nil && measure {
					result.chunks = audio.MeasureChunkLevels(result.chunks)
				}
				count = len(result.chunks)
			} else {
				result.err = streamSpeech(vadCtx, cfg, tr, dir, func(ch model.AudioChunk) error {
					if err := vadCtx.Err(); err != nil {
						return err
					}
					if measure && ch.Level == nil {
						// ponytail: only measure the finalized clip; a track-wide
						// quiet reference is unavailable before EOF.
						ch = audio.MeasureChunkLevels([]model.AudioChunk{ch})[0]
					}
					select {
					case vadEvents <- vadResult{index: i, chunks: []model.AudioChunk{ch}}:
						count++
						return nil
					case <-vadCtx.Done():
						return vadCtx.Err()
					}
				}, scanned)
			}
			if result.err == nil {
				scanned(tr.Duration)
			}
			trace.event("vad_finish", tr.SpeakerName, 0, 0, -1, "", -1, -1, -1, -1, -1, -1, fmt.Sprintf("chunks=%d", count))
		}(i, tr)
	}
	emit()
	type taskKey struct {
		track int
		chunk int
	}
	type transcribeTask struct {
		trackIndex int
		track      model.AudioTrack
		chunk      model.AudioChunk
		dispatched time.Time
	}
	type taskResult struct {
		server    int
		task      transcribeTask
		outputDir string
		segs      []model.Segment
		err       error
		evidence  *transcribe.ReviewEvidence
	}
	collectReview := func(res taskResult, skipped bool) {
		if review == nil {
			return
		}
		ch := res.task.chunk
		turn := contextualTurn{TrackIndex: res.task.trackIndex, ChunkIndex: ch.Index, Speaker: res.task.track.SpeakerName, ClipStartMS: ch.Start.Milliseconds(), DurationMS: ch.Duration.Milliseconds(), Level: ch.Level, Skipped: skipped || len(res.segs) == 0}
		if res.evidence != nil {
			e := res.evidence
			turn.Primary, turn.Alternate = e.Primary, e.Alternate
			turn.ReviewReason = e.ReviewReason
			if turn.ReviewReason == "" && turn.Alternate != "" {
				turn.ReviewReason = "alternate"
			}
		}
		if turn.Primary == "" && !skipped {
			var texts []string
			for _, seg := range res.segs {
				texts = append(texts, seg.Text)
			}
			turn.Primary = strings.Join(texts, " ")
		}
		*review = append(*review, turn)
	}
	type pendingTask struct {
		task              transcribeTask
		preferredEndpoint string
	}
	jobs := make([]chan transcribeTask, workerCount)
	taskResults := make(chan taskResult)
	for i := 0; i < workerCount; i++ {
		jobs[i] = make(chan transcribeTask, 1)
		server := i
		worker := workers[i]
		joined.Add(1)
		go func() {
			defer joined.Done()
			for {
				select {
				case task := <-jobs[server]:
					if ctx.Err() != nil {
						return
					}
					outputDir := filepath.Join(cfg.WorkDir, run, "transcription", task.track.DiscordHandle, fmt.Sprintf("chunk-%04d", task.chunk.Index))
					evidence := new(transcribe.ReviewEvidence)
					ss, err := worker.Client.Transcribe(ctx, transcribe.AudioInput{Path: task.chunk.Path, Speaker: task.track.SpeakerName, Duration: task.chunk.Duration, Start: task.chunk.Start, Level: task.chunk.Level}, transcribe.Options{OutputDir: outputDir, Review: evidence})
					select {
					case taskResults <- taskResult{server: server, task: task, outputDir: outputDir, segs: ss, err: err, evidence: evidence}:
					case <-ctx.Done():
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	active := make([]bool, workerCount)
	busy := make([]bool, workerCount)
	attempts := make([]map[taskKey]int, workerCount)
	exhausted := make([]map[taskKey]bool, workerCount)
	for i := 0; i < workerCount; i++ {
		active[i] = true
		attempts[i] = map[taskKey]int{}
		exhausted[i] = map[taskKey]bool{}
	}
	endpointWorkerCounts := map[string]int{}
	for _, worker := range workers {
		endpointWorkerCounts[transcriptionWorkerEndpointKey(worker)]++
	}
	canDisableWorker := func(server int) bool {
		if server < 0 || server >= len(workers) {
			return false
		}
		return endpointWorkerCounts[transcriptionWorkerEndpointKey(workers[server])] <= 1
	}
	taskID := func(task transcribeTask) taskKey { return taskKey{track: task.trackIndex, chunk: task.chunk.Index} }
	endpointTypes := map[string]bool{}
	for _, worker := range workers {
		endpointTypes[worker.Endpoint] = true
	}
	contentRejectedEndpoints := map[taskKey]map[string]error{}
	contentEndpointRejected := func(provider string, task transcribeTask) bool {
		rejected := contentRejectedEndpoints[taskID(task)]
		return rejected != nil && rejected[provider] != nil
	}
	recordContentRejected := func(provider string, task transcribeTask, err error) bool {
		key := taskID(task)
		rejected := contentRejectedEndpoints[key]
		if rejected == nil {
			rejected = map[string]error{}
			contentRejectedEndpoints[key] = rejected
		}
		rejected[provider] = err
		return len(rejected) >= len(endpointTypes)
	}
	trackChunks := make([][]model.AudioChunk, len(tracks))
	trackDone := make([]int, len(tracks))
	trackSegments := make([]int, len(tracks))
	byTrackChunk := make([]map[int][]model.Segment, len(tracks))
	for i := range byTrackChunk {
		byTrackChunk[i] = map[int][]model.Segment{}
	}
	var pending []pendingTask
	lastDispatchedTrack := -1
	totalTasks := 0
	doneTasks := 0
	var checkStop func()
	dispatch := func(server int, task transcribeTask) bool {
		checkStop()
		if stopping || ctx.Err() != nil || !active[server] || busy[server] {
			return false
		}
		task.dispatched = time.Now()
		if transcriptionStarted.IsZero() {
			transcriptionStarted = task.dispatched
		}
		jobs[server] <- task
		busy[server] = true
		lastDispatchedTrack = task.trackIndex
		progressMu.Lock()
		if progresses[task.trackIndex].Status == "ready" {
			progresses[task.trackIndex].Status = "active"
		}
		progresses[task.trackIndex].InFlight++
		workerStats[server].Status = "busy"
		workerStats[server].Attempts++
		progressMu.Unlock()
		return true
	}
	activeCount := func() int {
		n := 0
		for _, a := range active {
			if a {
				n++
			}
		}
		return n
	}
	busyCount := func() int {
		n := 0
		for _, b := range busy {
			if b {
				n++
			}
		}
		return n
	}
	traceEvent := func(event string, task transcribeTask, server int, detail string) {
		provider := ""
		if server >= 0 && server < len(workers) {
			provider = config.QwenProvider
		}
		trace.event(event, task.track.SpeakerName, task.chunk.Index, task.chunk.Duration, server, provider, busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, detail)
	}
	workerCooling := func(server int) bool {
		cooldownMu.Lock()
		defer cooldownMu.Unlock()
		if server < 0 || server >= len(workers) {
			return false
		}
		cooldown := endpointCooldowns[transcriptionWorkerEndpointKey(workers[server])]
		return cooldown != nil && time.Now().Before(cooldown.until)
	}
	hasCoolingContentCandidate := func(task transcribeTask) bool {
		for server := 0; server < workerCount; server++ {
			provider := workers[server].Endpoint
			if active[server] && !contentEndpointRejected(provider, task) && workerCooling(server) {
				return true
			}
		}
		return false
	}
	recordEndpointSuccess := func(server int) {
		cooldownMu.Lock()
		defer cooldownMu.Unlock()
		if server < 0 || server >= len(workers) {
			return
		}
		if cooldown := endpointCooldowns[transcriptionWorkerEndpointKey(workers[server])]; cooldown != nil {
			cooldown.consecutiveFailures = 0
		}
	}
	recordEndpointFailure := func(server int, err error, dispatchedAt time.Time) (bool, time.Duration) {
		if server < 0 || server >= len(workers) {
			return false, 0
		}
		if !retryableEndpointStatus(err) {
			return false, 0
		}
		cooldownMu.Lock()
		defer cooldownMu.Unlock()
		cooldownKey := transcriptionWorkerEndpointKey(workers[server])
		cooldown := endpointCooldowns[cooldownKey]
		now := time.Now()
		if cooldown != nil && now.Before(cooldown.until) {
			return false, 0
		}
		if cooldown == nil {
			cooldown = &endpointCooldown{}
			endpointCooldowns[cooldownKey] = cooldown
		}
		return cooldown.recordFailure(now, dispatchedAt, endpointCooldownFailureThreshold(cooldownKey, workers))
	}
	nextCooldownWake := func() (time.Time, bool) {
		cooldownMu.Lock()
		defer cooldownMu.Unlock()
		now := time.Now()
		var wake time.Time
		for _, cooldown := range endpointCooldowns {
			if cooldown == nil || !now.Before(cooldown.until) {
				continue
			}
			if wake.IsZero() || cooldown.until.Before(wake) {
				wake = cooldown.until
			}
		}
		return wake, !wake.IsZero()
	}
	hasEndpointCandidate := func(provider string, task transcribeTask) bool {
		if provider == "" {
			return false
		}
		key := taskID(task)
		for server := 0; server < workerCount; server++ {
			if workers[server].Endpoint == provider && active[server] && !exhausted[server][key] && !contentEndpointRejected(provider, task) && !workerCooling(server) {
				return true
			}
		}
		return false
	}
	canTry := func(server int, item pendingTask) bool {
		key := taskID(item.task)
		provider := workers[server].Endpoint
		if workerCooling(server) {
			return false
		}
		if contentEndpointRejected(provider, item.task) {
			return false
		}
		if item.preferredEndpoint != "" && hasEndpointCandidate(item.preferredEndpoint, item.task) && provider != item.preferredEndpoint {
			return false
		}
		return active[server] && !busy[server] && !exhausted[server][key]
	}
	fallbackEndpoint := func(server int, task transcribeTask) string {
		current := workers[server].Endpoint
		key := taskID(task)
		for i := 0; i < workerCount; i++ {
			provider := workers[i].Endpoint
			if provider == current || !active[i] || exhausted[i][key] || workerCooling(i) || contentEndpointRejected(provider, task) {
				continue
			}
			return provider
		}
		return ""
	}
	pickPending := func(server int) int {
		pick := -1
		bestDistance := len(tracks) + 1
		for i, item := range pending {
			if !canTry(server, item) {
				continue
			}
			distance := 1
			if lastDispatchedTrack >= 0 && len(tracks) > 0 {
				distance = (item.task.trackIndex - lastDispatchedTrack + len(tracks)) % len(tracks)
				if distance == 0 {
					distance = len(tracks)
				}
			}
			if pick == -1 || distance < bestDistance {
				pick = i
				bestDistance = distance
				if distance == 1 {
					break
				}
			}
		}
		return pick
	}
	fillIdle := func() bool {
		if stopping {
			return false
		}
		dispatched := false
		for server := 0; server < workerCount; server++ {
			if !active[server] || busy[server] {
				continue
			}
			i := pickPending(server)
			if i < 0 {
				continue
			}
			item := pending[i]
			if dispatch(server, item.task) {
				pending = append(pending[:i], pending[i+1:]...)
				progressMu.Lock()
				progresses[item.task.trackIndex].Queued--
				progressMu.Unlock()
				traceEvent("dispatch", item.task, server, "")
				dispatched = true
			}
		}
		if !dispatched && len(pending) == 0 && busyCount() < activeCount() && vadCompleted < len(tracks) {
			trace.event("starved_wait_vad", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, "")
		}
		return dispatched
	}
	enqueueFront := func(task transcribeTask, preferredEndpoint string) {
		pending = append([]pendingTask{{task: task, preferredEndpoint: preferredEndpoint}}, pending...)
		progressMu.Lock()
		progresses[task.trackIndex].Queued++
		progressMu.Unlock()
	}
	markETABaseline := func() {
		if vadCompleted == len(tracks) && etaBaselineTime.IsZero() {
			etaBaselineTime = time.Now()
			etaBaselineDone = doneTasks
		}
	}
	updateServerProgress := func(server int, status string, retries int) {
		progressMu.Lock()
		defer progressMu.Unlock()
		w := &workerStats[server]
		if w.Status != "busy" {
			w.Status = status
			if status == "healthy" {
				w.Status = "idle"
			}
		}
		w.Retries += retries
	}
	markTaskSkipped := func(res taskResult, reason error) {
		collectReview(res, true)
		trackIndex := res.task.trackIndex
		trackDone[trackIndex]++
		doneTasks++
		traceEvent("skip_content", res.task, res.server, reason.Error())
		progressMu.Lock()
		progresses[trackIndex].Current = trackDone[trackIndex]
		progresses[trackIndex].Segments = trackSegments[trackIndex]
		progresses[trackIndex].Skipped++
		workerStats[res.server].Skipped++

		if progresses[trackIndex].VADStatus == "done" && trackDone[trackIndex] == len(trackChunks[trackIndex]) {
			progresses[trackIndex].Status = "done"
		}
		progressMu.Unlock()
		updateServerProgress(res.server, "healthy", 0)
		fillIdle()
	}
	pendingTaskDetail := func() string {
		if len(pending) == 0 {
			return "no pending chunk"
		}
		task := pending[0].task
		return fmt.Sprintf("pending chunk speaker=%s handle=%s chunk=%d path=%s", task.track.SpeakerName, task.track.DiscordHandle, task.chunk.Index, task.chunk.Path)
	}
	var lastErr error
	requestStop := func(reason string) {
		if stopping {
			return
		}
		progressMu.Lock()
		stopping = true
		stopReason = reason
		stopDrainIdleSince = time.Time{}
		progressMu.Unlock()
		trace.event("stop_requested", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, reason)
		cancelVAD()
	}
	stopFileRequested := func() bool {
		if stopPath == "" {
			return false
		}
		_, err := os.Stat(stopPath)
		return err == nil
	}
	stopC := stop
	stopPollTicker := time.NewTicker(stopPollInterval)
	defer stopPollTicker.Stop()
	checkStop = func() {
		if stopping {
			return
		}
		select {
		case <-stopC:
			requestStop("interrupt")
			stopC = nil
		default:
		}
		if !stopping && stopFileRequested() {
			requestStop("stop file")
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		checkStop()
		if !stopping && vadCompleted == len(tracks) && doneTasks == totalTasks && len(pending) == 0 && busyCount() == 0 {
			break
		}
		fillIdle()
		emit()
		if stopping && vadCompleted == len(tracks) && busyCount() == 0 {
			if stopDrainIdleSince.IsZero() {
				progressMu.Lock()
				stopDrainIdleSince = time.Now()
				progressMu.Unlock()
				trace.event("stop_drain_idle", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, fmt.Sprintf("grace=%ds", cfg.StopDrainGraceSeconds))
				emit()
			}
			if cfg.StopDrainGraceSeconds > 0 && time.Since(stopDrainIdleSince) < time.Duration(cfg.StopDrainGraceSeconds)*time.Second {
				// Inference backends can keep GPU work alive briefly after the
				// HTTP response returns. Keep the process alive so clean stop means
				// app-side requests are drained and backends get a quiet period.
			} else {
				trace.event("stopped", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, stopReason)
				return nil, stoppedError{reason: stopReason}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !stopping && activeCount() == 0 && (len(pending) > 0 || busyCount() > 0) {
			cancel()
			provider := "Qwen workers"
			return nil, fmt.Errorf("all %s disabled after repeated chunk failures (%s): %w", provider, pendingTaskDetail(), lastErr)
		}
		cooldownWake, hasCooldownWake := nextCooldownWake()
		if !stopping && busyCount() == 0 && len(pending) > 0 && !hasCooldownWake {
			cancel()
			provider := "Qwen workers"
			return nil, fmt.Errorf("no %s remain available for %s after retries: %w", provider, pendingTaskDetail(), lastErr)
		}
		var cooldownC <-chan time.Time
		var cooldownTimer *time.Timer
		if !stopping && len(pending) > 0 && hasCooldownWake {
			wait := time.Until(cooldownWake)
			if wait < 0 {
				wait = 0
			}
			cooldownTimer = time.NewTimer(wait)
			cooldownC = cooldownTimer.C
		}
		select {
		case <-vadStarted:
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
		case res := <-vadEvents:
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
			checkStop()
			i := res.index
			if res.err != nil {
				progressMu.Lock()
				if stopping && errors.Is(res.err, context.Canceled) {
					vadCompleted++
					progresses[i].Status = "stopped"
					progresses[i].VADStatus = "stopped"
					progressMu.Unlock()
					trace.event("vad_stopped", tracks[i].SpeakerName, 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, stopReason)
					continue
				}
				progresses[i].Status = "failed"
				progresses[i].VADStatus = "failed"
				progressMu.Unlock()
				return nil, res.err
			}
			trackChunks[i] = append(trackChunks[i], res.chunks...)
			totalTasks += len(res.chunks)
			for _, ch := range res.chunks {
				task := transcribeTask{trackIndex: i, track: tracks[i], chunk: ch}
				pending = append(pending, pendingTask{task: task})
				traceEvent("enqueue_chunk", task, -1, "")
			}
			progressMu.Lock()
			p := &progresses[i]
			p.Total += len(res.chunks)
			p.Queued += len(res.chunks)
			if len(res.chunks) > 0 && p.Status == "detecting speech" {
				p.Status = "ready"
			}
			if res.done {
				vadCompleted++
				p.VADStatus = "done"
				if p.Current == p.Total {
					p.Status = "done"
				}
				markETABaseline()
			}
			progressMu.Unlock()
			if res.done {
				trace.event("vad_done", tracks[i].SpeakerName, 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, fmt.Sprintf("chunks=%d", len(trackChunks[i])))
				traceEvent("enqueue_track", transcribeTask{trackIndex: i, track: tracks[i]}, -1, fmt.Sprintf("chunks=%d", len(trackChunks[i])))
			}
			fillIdle()

		case res := <-taskResults:
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
			busy[res.server] = false
			progressMu.Lock()
			workerStats[res.server].Status = "idle"
			if res.err != nil {
				workerStats[res.server].Failures++
			} else {
				workerStats[res.server].Completed++
			}
			progressMu.Unlock()
			if res.err != nil {
				progressMu.Lock()
				if progresses[res.task.trackIndex].InFlight > 0 {
					progresses[res.task.trackIndex].InFlight--
				}
				progressMu.Unlock()
				lastErr = res.err
				key := taskID(res.task)
				attempts[res.server][key]++
				attempt := attempts[res.server][key]
				provider := workers[res.server].Endpoint
				exhaustedAttempt := attempt > cfg.TranscriptionRetryAttempts
				if transcribe.IsContentError(res.err) {
					rawPath := preserveTranscriptionErrorResponse(res.outputDir, res.server, attempt)
					if !exhaustedAttempt {
						if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, NextEndpoint: provider, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: "retrying", RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
							cancel()
							return nil, err
						}
						if dispatch(res.server, res.task) {
							traceEvent("retry_dispatch", res.task, res.server, fmt.Sprintf("attempt=%d content_error=true", attempt))
							updateServerProgress(res.server, "retrying", 1)
						} else {
							enqueueFront(res.task, provider)
						}
						continue
					}
					allContentRejected := recordContentRejected(provider, res.task, res.err)
					nextEndpoint := fallbackEndpoint(res.server, res.task)
					if nextEndpoint == "" && !allContentRejected && hasCoolingContentCandidate(res.task) {
						if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: "content-rejected", RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
							cancel()
							return nil, err
						}
						enqueueFront(res.task, "")
						traceEvent("content_rejected", res.task, res.server, fmt.Sprintf("attempt=%d waiting_for_cooldown=true", attempt))
						updateServerProgress(res.server, "healthy", 1)
						continue
					}
					if nextEndpoint != "" && !allContentRejected {
						if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, NextEndpoint: nextEndpoint, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: "content-rejected", RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
							cancel()
							return nil, err
						}
						enqueueFront(res.task, nextEndpoint)
						traceEvent("content_rejected", res.task, res.server, fmt.Sprintf("attempt=%d next_endpoint=%s", attempt, nextEndpoint))
						updateServerProgress(res.server, "healthy", 1)
						continue
					}
					if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: "skipped-content", RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
						cancel()
						return nil, err
					}
					markTaskSkipped(res, res.err)
					continue
				}
				status := "fallback"
				if exhaustedAttempt {
					exhausted[res.server][key] = true
					status = "degraded"
					if canDisableWorker(res.server) && len(exhausted[res.server]) >= cfg.TranscriptionMaxChunkFailures {
						active[res.server] = false
						status = "disabled"
					}
				}
				cooled, cooldownDuration := recordEndpointFailure(res.server, res.err, res.task.dispatched)
				if cooled {
					status = "cooldown"
					traceEvent("endpoint_cooldown_start", res.task, res.server, cooldownDuration.String())
				}
				nextEndpoint := fallbackEndpoint(res.server, res.task)
				if nextEndpoint != "" {
					rawPath := preserveTranscriptionErrorResponse(res.outputDir, res.server, attempt)
					if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, NextEndpoint: nextEndpoint, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: status, RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
						cancel()
						return nil, err
					}
					enqueueFront(res.task, nextEndpoint)
					traceEvent("fallback", res.task, res.server, fmt.Sprintf("attempt=%d next_endpoint=%s status=%s", attempt, nextEndpoint, status))
					progressStatus := "retrying"
					if cooled || exhaustedAttempt {
						progressStatus = status
					}
					if !active[res.server] {
						progressStatus = "disabled"
					}
					updateServerProgress(res.server, progressStatus, 1)
					continue
				}
				if !exhaustedAttempt {
					rawPath := preserveTranscriptionErrorResponse(res.outputDir, res.server, attempt)
					if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, NextEndpoint: provider, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: "retrying", RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
						cancel()
						return nil, err
					}
					if dispatch(res.server, res.task) {
						traceEvent("retry_dispatch", res.task, res.server, fmt.Sprintf("attempt=%d", attempt))
						updateServerProgress(res.server, "retrying", 1)
					} else {
						enqueueFront(res.task, provider)
					}
					continue
				}
				rawPath := preserveTranscriptionErrorResponse(res.outputDir, res.server, attempt)
				if err := appendTranscriptionErrorLogEntry(transcriptionErrorLogPath(cfg, run), transcriptionErrorLogEntry{At: time.Now(), Endpoint: workers[res.server].Endpoint, Speaker: res.task.track.SpeakerName, Handle: res.task.track.DiscordHandle, ChunkIndex: res.task.chunk.Index, ChunkPath: res.task.chunk.Path, Worker: res.server, Attempt: attempt, Status: status, RawResponsePath: rawPath, Err: res.err.Error()}); err != nil {
					cancel()
					return nil, err
				}
				enqueueFront(res.task, "")
				traceEvent("requeue", res.task, res.server, fmt.Sprintf("attempt=%d status=%s", attempt, status))
				if !active[res.server] {
					status = "disabled"
				}
				updateServerProgress(res.server, status, 1)
				continue
			}
			collectReview(res, false)
			for i := range res.segs {
				res.segs[i].Start += res.task.chunk.Start
				res.segs[i].End += res.task.chunk.Start
			}
			trackIndex := res.task.trackIndex
			byTrackChunk[trackIndex][res.task.chunk.Index] = res.segs
			trackDone[trackIndex]++
			trackSegments[trackIndex] += len(res.segs)
			doneTasks++
			traceEvent("complete", res.task, res.server, fmt.Sprintf("segments=%d", len(res.segs)))
			recordEndpointSuccess(res.server)
			progressStatus := "healthy"
			if workerCooling(res.server) {
				progressStatus = "cooldown"
			}
			updateServerProgress(res.server, progressStatus, 0)
			progressMu.Lock()
			if len(res.segs) == 0 {
				if res.evidence.ReviewReason == "glossary_echo" {
					glossaryEchoes++
				} else {
					emptyChunks++
				}
			}
			if progresses[trackIndex].InFlight > 0 {
				progresses[trackIndex].InFlight--
			}
			progresses[trackIndex].Current = trackDone[trackIndex]
			progresses[trackIndex].Segments = trackSegments[trackIndex]

			if progresses[trackIndex].VADStatus == "done" && trackDone[trackIndex] == len(trackChunks[trackIndex]) {
				progresses[trackIndex].Status = "done"
			}
			progressMu.Unlock()
			fillIdle()

		case <-cooldownC:
			trace.event("endpoint_cooldown_expired", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, "")
		case <-stopC:
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
			requestStop("interrupt")
			stopC = nil
		case <-stopPollTicker.C:
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
			if !stopping && stopFileRequested() {
				requestStop("stop file")
			}
		case <-ctx.Done():
			if cooldownTimer != nil {
				cooldownTimer.Stop()
			}
			return nil, ctx.Err()
		}
	}
	cancel()
	trace.event("finish", "", 0, 0, -1, "", busyCount(), activeCount(), len(pending), totalTasks, doneTasks, vadCompleted, "")
	if review != nil {
		sort.Slice(*review, func(i, j int) bool {
			a, b := (*review)[i], (*review)[j]
			if a.ClipStartMS != b.ClipStartMS {
				return a.ClipStartMS < b.ClipStartMS
			}
			if a.TrackIndex != b.TrackIndex {
				return a.TrackIndex < b.TrackIndex
			}
			return a.ChunkIndex < b.ChunkIndex
		})
		for i := range *review {
			(*review)[i].ID = i + 1
		}
	}
	var segs []model.Segment
	for i, chunks := range trackChunks {
		for _, ch := range chunks {
			segs = append(segs, byTrackChunk[i][ch.Index]...)
		}
	}
	sort.SliceStable(segs, func(i, j int) bool {
		if segs[i].Start != segs[j].Start {
			return segs[i].Start < segs[j].Start
		}
		return segs[i].End < segs[j].End
	})
	return segs, nil
}
