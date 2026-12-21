package campaign

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

var folderRE = regexp.MustCompile(`^(\d+)[a-z]?\s+([^\s]+)\s+-\s+(.+)$`)

func Discover(cfg config.Config) ([]model.Campaign, error) {
	entries, err := os.ReadDir(cfg.CampaignRoot())
	if err != nil {
		return nil, err
	}
	var out []model.Campaign
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		m := folderRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		day, _ := strconv.Atoi(m[1])
		p := filepath.Join(cfg.CampaignRoot(), e.Name())
		out = append(out, model.Campaign{DayNumber: day, Weekday: m[2], Title: m[3], Path: p, CharactersPath: filepath.Join(p, cfg.CharactersFileName), GlossaryPath: filepath.Join(p, cfg.GlossaryFileName)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no campaign folders found under %s", cfg.CampaignRoot())
	}
	return out, nil
}

func ID(c model.Campaign) string { return safe(fmt.Sprintf("%d-%s", c.DayNumber, c.Title)) }
func safe(s string) string {
	b := []rune{}
	dash := false
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if ok {
			b = append(b, r)
			dash = false
		} else if !dash {
			b = append(b, '-')
			dash = true
		}
	}
	for len(b) > 0 && b[len(b)-1] == '-' {
		b = b[:len(b)-1]
	}
	return string(b)
}
