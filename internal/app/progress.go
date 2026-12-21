package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// progressSnapshot is an allowlist: speaker identities and progress only; no endpoints, paths, raw errors or transcript text.
type progressSnapshot struct {
	Phase           string            `json:"phase"`
	StartedAt       time.Time         `json:"started_at"`
	FinishedAt      *time.Time        `json:"finished_at,omitempty"`
	ElapsedSeconds  int64             `json:"elapsed_seconds"`
	ETASeconds      *int64            `json:"eta_seconds"`
	ETAStatus       string            `json:"eta_status"`
	KnownChunks     int               `json:"known_chunks"`
	CompletedChunks int               `json:"completed_chunks"`
	SkippedChunks   int               `json:"skipped_chunks"`
	EmptyChunks     int               `json:"empty_chunks"`
	GlossaryEchoes  int               `json:"glossary_echoes"`
	QueuedChunks    int               `json:"queued_chunks"`
	BusyWorkers     int               `json:"busy_workers"`
	VADPending      int               `json:"vad_pending"`
	VADRunning      int               `json:"vad_running"`
	VADConcurrency  int               `json:"vad_concurrency"`
	TotalsKnown     bool              `json:"totals_known"`
	Retries         int               `json:"retries"`
	Failures        int               `json:"failures"`
	DrainSeconds    int64             `json:"drain_seconds"`
	StopReason      string            `json:"stop_reason,omitempty"`
	OutputsWritten  bool              `json:"outputs_written"`
	ExitCode        *int              `json:"exit_code,omitempty"`
	Speakers        []speakerProgress `json:"speakers"`
	Workers         []workerProgress  `json:"workers"`
}

type speakerProgress struct {
	ID              int     `json:"id"`
	Discord         string  `json:"discord"`
	CastName        string  `json:"cast_name"`
	ScannedSeconds  float64 `json:"scanned_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	VADStatus       string  `json:"vad_status"`
	Status          string  `json:"status"`
	Total           int     `json:"known_chunks"`
	Current         int     `json:"completed_chunks"`
	InFlight        int     `json:"in_flight"`
	Queued          int     `json:"queued"`
	Segments        int     `json:"segments"`
	Skipped         int     `json:"skipped"`
}

type workerProgress struct {
	ID              int    `json:"id"`
	Provider        string `json:"provider"`
	Status          string `json:"status"`
	Attempts        int    `json:"attempts"`
	Completed       int    `json:"completed"`
	Retries         int    `json:"retries"`
	Failures        int    `json:"failures"`
	Skipped         int    `json:"skipped"`
	CooldownSeconds int64  `json:"cooldown_seconds"`
}

// Snapshots are immutable after publication; scheduler builds fresh slices.
type progressState struct {
	mu      sync.Mutex
	value   progressSnapshot
	changed chan struct{}
}

func newProgress(start time.Time) *progressState {
	return &progressState{value: progressSnapshot{Phase: "preparing", StartedAt: start, ETAStatus: "waiting for VAD", Speakers: []speakerProgress{}, Workers: []workerProgress{}}, changed: make(chan struct{})}
}

func (p *progressState) update(fn func(*progressSnapshot)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(&p.value)
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *progressState) snapshot() (progressSnapshot, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.value
	now := time.Now()
	if s.FinishedAt != nil {
		now = *s.FinishedAt
	}
	s.ElapsedSeconds = int64(now.Sub(s.StartedAt).Seconds())
	return s, p.changed
}

func (p *progressState) phase(phase string) {
	p.update(func(s *progressSnapshot) {
		s.Phase = phase
		s.ETASeconds = nil
		s.ETAStatus = "not available"
	})
}

func (p *progressState) finalSnapshot(code int, reason string, outputsWritten bool) progressSnapshot {
	snapshot, _ := p.snapshot()
	now := time.Now()
	snapshot.FinishedAt, snapshot.ExitCode = &now, &code
	snapshot.OutputsWritten, snapshot.StopReason = outputsWritten, reason
	snapshot.ETASeconds, snapshot.ETAStatus = nil, "not available"
	snapshot.DrainSeconds = 0
	snapshot.Phase = "failed"
	if code == 0 {
		snapshot.Phase = "completed"
	} else if code == ExitStopped {
		snapshot.Phase = "stopped"
	}
	snapshot.ElapsedSeconds = int64(now.Sub(snapshot.StartedAt).Seconds())
	// Retain the counts of work abandoned on exit, but don't imply it is still running.
	snapshot.Workers = append([]workerProgress{}, snapshot.Workers...)
	snapshot.Speakers = append([]speakerProgress{}, snapshot.Speakers...)
	for i := range snapshot.Workers {
		w := &snapshot.Workers[i]
		if w.Status == "busy" {
			w.Status = "interrupted"
		}
	}
	for i := range snapshot.Speakers {
		p := &snapshot.Speakers[i]
		if p.VADStatus == "detecting speech" {
			p.VADStatus = "interrupted"
		}
		if p.Status != "done" && p.Status != "failed" && p.Status != "stopped" {
			p.Status = "interrupted"
		}
	}
	return snapshot
}

//go:embed progress.html
var progressHTML []byte

func startProgress(addr string, state *progressState) (string, *http.Server, error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, port, err := net.SplitHostPort(addr)
	if _, portErr := strconv.ParseUint(port, 10, 16); err != nil || host != "127.0.0.1" || portErr != nil {
		return "", nil, fmt.Errorf("--progress-addr must be 127.0.0.1:PORT (0 selects a free port)")
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return "", nil, err
	}
	bound := ln.Addr().String()
	srv := &http.Server{ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 10 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		if r.Host != bound {
			http.Error(w, "Invalid host", http.StatusForbidden)
			return
		}
		// Names are local-only. Block cross-origin browser requests even when
		// they target the correct loopback Host (including other local ports).
		origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
		if (origin != "" && origin != "http://"+bound) || (site != "" && site != "same-origin" && site != "none") {
			http.Error(w, "Invalid origin", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Read only", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(progressHTML)
		case "/api/progress":
			w.Header().Set("Content-Type", "application/json")
			s, _ := state.snapshot()
			_ = json.NewEncoder(w).Encode(s)
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			controller := http.NewResponseController(w)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				s, changed := state.snapshot()
				b, err := json.Marshal(s)
				if err != nil {
					return
				}
				_ = controller.SetWriteDeadline(time.Now().Add(3 * time.Second))
				if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
					return
				}
				if err := controller.Flush(); err != nil || s.FinishedAt != nil {
					return
				}
				select {
				case <-changed:
				case <-ticker.C:
				case <-r.Context().Done():
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	})
	go func() { _ = srv.Serve(ln) }()
	return "http://" + bound, srv, nil
}

func closeProgress(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}
