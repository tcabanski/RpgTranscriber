package campaign

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

var inputRE = regexp.MustCompile(`^\s*(\d+)[a-z]?\s+(.+?)\s*$`)

func Match(cfg config.Config, input string) (model.Campaign, error) {
	camps, err := Discover(cfg)
	if err != nil {
		return model.Campaign{}, err
	}
	m := inputRE.FindStringSubmatch(input)
	if m == nil {
		return model.Campaign{}, fmt.Errorf("campaign must start with exact day number, e.g. '1 Copper Lantern'")
	}
	day, _ := strconv.Atoi(m[1])
	query := m[2]
	type scored struct {
		c     model.Campaign
		score float64
	}
	var ss []scored
	for _, c := range camps {
		if cfg.RequireExactDayNumber && c.DayNumber != day {
			continue
		}
		ss = append(ss, scored{c, similarity(query, c.Title)})
	}
	if len(ss) == 0 {
		return model.Campaign{}, fmt.Errorf("no campaigns found for day %d", day)
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].score > ss[j].score })
	if ss[0].score < cfg.CampaignMatchMinScore {
		return model.Campaign{}, fmt.Errorf("no campaign title match for %q on day %d; best candidate %q score %.2f", query, day, ss[0].c.Title, ss[0].score)
	}
	if len(ss) > 1 && ss[0].score == ss[1].score {
		return model.Campaign{}, fmt.Errorf("ambiguous campaign %q: %q and %q", input, ss[0].c.Title, ss[1].c.Title)
	}
	return ss[0].c, nil
}

func similarity(a, b string) float64 {
	a = norm(a)
	b = norm(b)
	if a == b {
		return 1
	}
	if strings.Contains(b, a) || strings.Contains(a, b) {
		return 0.95
	}
	aw := strings.Fields(a)
	bw := map[string]bool{}
	for _, w := range strings.Fields(b) {
		bw[w] = true
	}
	if len(aw) == 0 {
		return 0
	}
	hit := 0
	for _, w := range aw {
		if bw[w] {
			hit++
		}
	}
	return float64(hit) / float64(len(aw))
}
func norm(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.ReplaceAll(s, "-", " "))), " ")
}
