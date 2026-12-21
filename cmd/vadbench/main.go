package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"time"

	"rpg-transcriber/internal/audio"
	"rpg-transcriber/internal/config"
)

type span struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

type setting struct {
	Threshold      float64   `json:"threshold"`
	MinSpeechMS    int       `json:"min_speech_ms"`
	Spans          []span    `json:"spans"`
	Coverage       *coverage `json:"reference_coverage,omitempty"`
	HybridSpans    *[]span   `json:"hybrid_spans,omitempty"`
	HybridCoverage *coverage `json:"hybrid_reference_coverage,omitempty"`
}

type coverage struct {
	Windows    int     `json:"windows"`
	Covered    int     `json:"covered"`
	Fraction   float64 `json:"fraction"`
	ExtraClips int     `json:"extra_clips"`
}

// Coverage counts windows with any positive overlap, and clips with none.
func compare(spans, refs []span) coverage {
	c := coverage{Windows: len(refs)}
	matched := make([]bool, len(spans))
	for _, ref := range refs {
		covered := false
		for i, s := range spans {
			if s.Start < ref.End && ref.Start < s.End {
				covered, matched[i] = true, true
			}
		}
		if covered {
			c.Covered++
		}
	}
	for _, hit := range matched {
		if !hit {
			c.ExtraClips++
		}
	}
	if c.Windows > 0 {
		c.Fraction = float64(c.Covered) / float64(c.Windows)
	}
	return c
}

func readReferences(path string, duration float64) ([]span, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var refs []span
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&refs); err != nil {
		return nil, err
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("expected one JSON array of reference windows")
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("expected at least one reference window")
	}
	for i, r := range refs {
		if math.IsNaN(r.Start) || math.IsNaN(r.End) || r.Start < 0 || r.End <= r.Start || r.End > duration {
			return nil, fmt.Errorf("invalid reference window %d: %+v", i+1, r)
		}
	}
	return refs, nil
}

func main() {
	path := flag.String("pcm", "", "mono 16 kHz S16LE PCM file")
	provider := flag.String("provider", "silero", "silero or webrtc (binary scores, compares minimum speech only)")
	mode := flag.Int("mode", 2, "WebRTC aggressiveness (0-3)")
	hybrid := flag.Bool("hybrid", false, "also compare Silero with isolated short replies and uncovered longer WebRTC speech rescued in one shared pass")
	runs := flag.Int("runs", 1, "number of timed detector passes; all settings share each pass")
	refsPath := flag.String("references", "", `optional JSON array of one-word windows in seconds: [{"start":1.2,"end":1.5}]; coverage = windows overlapping a clip, extra clips = clips overlapping no window`)
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: vadbench -pcm track.pcm [-runs 1] [-references words.json]\nCompares Silero threshold/min-speech settings .5/100, .5/64, .4/64, .35/64, .3/64 with 500ms silence and 200ms padding. Output JSON ranges in seconds.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *path == "" || *runs < 1 || *mode < 0 || *mode > 3 || (*provider != "silero" && *provider != "webrtc") || (*hybrid && *provider != "silero") {
		flag.Usage()
		os.Exit(2)
	}
	pcm, err := os.Open(*path)
	if err != nil {
		log.Fatal(err)
	}
	defer pcm.Close()
	info, err := pcm.Stat()
	if err != nil {
		log.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Size()%2 != 0 {
		log.Fatal("expected a regular PCM file with complete 16-bit samples")
	}
	duration := float64(info.Size()) / 32000
	var refs []span
	if *refsPath != "" {
		refs, err = readReferences(*refsPath, duration)
		if err != nil {
			log.Fatal(err)
		}
	}
	settings := []setting{{Threshold: .5, MinSpeechMS: 100}, {Threshold: .5, MinSpeechMS: 64}, {Threshold: .4, MinSpeechMS: 64}, {Threshold: .35, MinSpeechMS: 64}, {Threshold: .3, MinSpeechMS: 64}}
	if *provider == "webrtc" {
		settings = settings[:2]
		for i := range settings {
			settings[i].Threshold = 1
		}
	}
	var configs []config.Config
	for _, s := range settings {
		configs = append(configs, config.Config{VADProvider: *provider, WebRTCMode: *mode, SileroVADThreshold: s.Threshold, VADMinSilenceMS: 500, VADSpeechPadMS: 200, VADMinSpeechMS: s.MinSpeechMS})
	}
	result := struct {
		Provider     string    `json:"provider"`
		Mode         int       `json:"mode"`
		AudioSeconds float64   `json:"audio_seconds"`
		RunSeconds   []float64 `json:"run_seconds"`
		Settings     []setting `json:"settings"`
	}{Provider: *provider, Mode: *mode, AudioSeconds: duration, Settings: settings}
	for i := 0; i < *runs; i++ {
		if _, err := pcm.Seek(0, 0); err != nil {
			log.Fatal(err)
		}
		start := time.Now()
		ctx := context.Background()
		ranges, err := audio.DetectPCMVariants(ctx, bufio.NewReader(pcm), configs)
		if err != nil {
			log.Fatal(err)
		}
		hybridRanges := ranges
		if *hybrid {
			hybridRanges, err = audio.RescuePCMVariants(ctx, pcm, info.Size(), *mode, ranges)
			if err != nil {
				log.Fatal(err)
			}
		}
		result.RunSeconds = append(result.RunSeconds, time.Since(start).Seconds())
		if i == 0 {
			for j, rs := range ranges {
				s := &settings[j]
				s.Spans = make([]span, 0, len(rs))
				for _, r := range rs {
					s.Spans = append(s.Spans, span{r.Start.Seconds(), r.End.Seconds()})
				}
				if refs != nil {
					c := compare(s.Spans, refs)
					s.Coverage = &c
				}
				if *hybrid {
					spans := make([]span, 0, len(hybridRanges[j]))
					for _, r := range hybridRanges[j] {
						spans = append(spans, span{r.Start.Seconds(), r.End.Seconds()})
					}
					s.HybridSpans = &spans
					if refs != nil {
						c := compare(spans, refs)
						s.HybridCoverage = &c
					}
				}
			}
		}
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		log.Fatal(err)
	}
}
