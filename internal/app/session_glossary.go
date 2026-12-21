package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/campaign"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/glossary"
	"rpg-transcriber/internal/model"
	"rpg-transcriber/internal/transcribe"
)

func GlossaryPreview(ctx context.Context, out io.Writer, configPath, campaignName string, session, limit int) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	camp, err := campaign.Match(cfg, campaignName)
	if err != nil {
		return err
	}
	report, err := prepareSessionGlossary(ctx, io.Discard, cfg, camp, session, limit)
	if err != nil {
		return err
	}
	if err := cache.WriteJSON(sessionReportPath(cfg, camp, session, "preview"), report); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

func validateSessionOptions(session, limit int) error {
	if session <= 0 || limit < 0 {
		return fmt.Errorf("session and glossary limit must be positive; glossary limit requires session")
	}
	return nil
}

func sessionReportPath(cfg config.Config, camp model.Campaign, session int, phase string) string {
	return filepath.Join(cfg.WorkDir, "session-glossary", campaign.ID(camp), fmt.Sprint(session), phase+".json")
}

func checkSessionPreflight(path string, report glossary.SessionReport) error {
	previous, exists, err := cache.ReadJSON[glossary.SessionReport](path)
	if err != nil {
		return err
	}
	if exists && !reflect.DeepEqual(previous, report) {
		return fmt.Errorf("Qwen session glossary drift: %s; archive/remove prior session reports to intentionally reselect", path)
	}
	return nil
}

func prepareSessionGlossary(ctx context.Context, out io.Writer, cfg config.Config, camp model.Campaign, session, limit int) (glossary.SessionReport, error) {
	if limit == 0 {
		limit = glossary.DefaultSessionLimit
	}
	report, err := glossary.SelectSession(camp, session, limit)
	if err != nil {
		return report, err
	}
	if err := fitQwenSession(ctx, &report); err != nil {
		return report, err
	}
	for _, phase := range []string{"preview", "diagnose", "generate"} {
		if err := checkSessionPreflight(sessionReportPath(cfg, camp, session, phase), report); err != nil {
			return report, err
		}
	}
	if len(report.RenderOmitted) > 0 {
		fmt.Fprintf(out, "warning: session glossary rendering omitted %q (Qwen context budget)\n", report.RenderOmitted)
	}
	return report, nil
}

func fitQwenSession(ctx context.Context, report *glossary.SessionReport) error {
	kept, err := (transcribe.LocalASR{}).FitContext(ctx, report.Selected)
	if err != nil {
		return fmt.Errorf("Qwen context preflight: %w", err)
	}
	// Deliberately invalidate reports produced using the old worker tokenizer.
	report.RendererVersion = "qwen-llama-context-v1"
	for _, term := range report.Ranked {
		if term.Required {
			for _, omitted := range report.Selected[kept:] {
				if omitted == term.Term {
					return fmt.Errorf("Qwen context budget omits required term %q", omitted)
				}
			}
		}
	}
	report.Terms = report.Terms[:kept]
	report.RenderOmitted = append(report.RenderOmitted, report.Selected[kept:]...)
	report.Rendered = strings.Join(report.Terms, ", ")
	return nil
}
