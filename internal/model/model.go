package model

import "time"

type Campaign struct {
	DayNumber      int
	Weekday        string
	Title          string
	Path           string
	CharactersPath string
	GlossaryPath   string
}

type Character struct {
	PCName  string
	Discord string
	Player  string
	IsGM    bool
	Line    int
}

type AudioTrack struct {
	Path          string
	OriginalName  string
	DiscordHandle string
	SpeakerName   string
	CastMatched   bool
	StartTime     time.Duration
	Duration      time.Duration
}

type AudioChunk struct {
	Path     string
	Index    int
	Start    time.Duration
	Duration time.Duration
	Level    *AudioLevel
}

// Nil values mean unknown; exact silence has no finite dBFS.
// Measurements are read-only once the track is dispatched.
type AudioLevel struct {
	DBFS          *float64 `json:"dbfs,omitempty"`
	ReferenceDBFS *float64 `json:"reference_dbfs,omitempty"`
	Silent        bool     `json:"silent,omitempty"`
	Quiet         *bool    `json:"quiet,omitempty"`
}

type Segment struct {
	Speaker string
	Start   time.Duration
	End     time.Duration
	Text    string
}

type PromptName struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Line   int    `json:"line"`
}
