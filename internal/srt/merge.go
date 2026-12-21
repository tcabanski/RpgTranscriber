package srt

import (
	"sort"
	"strings"

	"rpg-transcriber/internal/model"
)

func Merge(in []model.Segment) []model.Segment {
	out := []model.Segment{}
	for _, s := range in {
		s.Text = strings.Join(strings.Fields(s.Text), " ")
		if s.Text != "" {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		if out[i].End != out[j].End {
			return out[i].End < out[j].End
		}
		return out[i].Speaker < out[j].Speaker
	})
	return out
}
