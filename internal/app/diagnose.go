package app

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"

	"rpg-transcriber/internal/audio"
	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/campaign"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/transcribe"
)

const (
	ExitInput      = 2
	ExitCharacters = 3
	ExitTimestamps = 4
	ExitDependency = 5
	ExitStopped    = 130
)

type DiagnoseOptions struct {
	ConfigPath, Campaign, AudioZip string
	Session, GlossaryLimit         int
}

func Diagnose(ctx context.Context, out io.Writer, opt DiagnoseOptions) int {
	if err := validateSessionOptions(opt.Session, opt.GlossaryLimit); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	cfg, err := config.Load(opt.ConfigPath)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	fprintf(out, "config: ok\n")
	for _, tool := range []string{cfg.FFmpegPath, cfg.FFprobePath} {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(out, "dependency missing: %s\n", tool)
			return ExitDependency
		}
	}
	if err := audio.CheckSileroVAD(ctx, cfg); err != nil {
		fmt.Fprintln(out, err)
		return ExitDependency
	}
	camp, err := campaign.Match(cfg, opt.Campaign)
	if err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	fprintf(out, "campaign: %s\n", camp.Path)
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
	failed := false
	for _, endpoint := range cfg.LocalASRURLs {
		if err := (transcribe.LocalASR{Endpoint: endpoint, Context: report.Rendered}).Probe(ctx); err != nil {
			fmt.Fprintf(out, "Qwen %s transcription probe: %v\n", endpoint, err)
			failed = true
			continue
		}
		fmt.Fprintf(out, "Qwen %s transcription probe: ok\n", endpoint)
	}
	if failed {
		return ExitDependency
	}
	if opt.AudioZip != "" {
		tracks, warnings, err := audio.UnzipFLACStrict(opt.AudioZip, filepath.Join(cfg.WorkDir, "diagnose", "audio"), chars)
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
	}
	path := sessionReportPath(cfg, camp, opt.Session, "diagnose")
	if err := cache.WriteJSON(path, report); err != nil {
		fmt.Fprintln(out, err)
		return ExitInput
	}
	fprintf(out, "session glossary: %s names=%d\n", path, len(report.Terms))
	fprintf(out, "diagnose: ok\n")
	return 0
}
func fprintf(w io.Writer, f string, a ...any) { fmt.Fprintf(w, f, a...) }
