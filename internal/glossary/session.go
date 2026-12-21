package glossary

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

const DefaultSessionLimit = 35

type SessionSource struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Missing bool   `json:"missing"`
}

type SessionTerm struct {
	Term     string   `json:"term"`
	Score    int      `json:"score"`
	Reasons  []string `json:"reasons"`
	Required bool     `json:"required"`
	Omission string   `json:"omission"`
}

type sessionCandidate struct {
	SessionTerm
	key     string
	length  int
	pattern *regexp.Regexp
	prep    bool
	recent  int
	older   int
}

type SessionReport struct {
	Session          int             `json:"session"`
	Limit            int             `json:"limit"`
	HistoryOnlyLimit int             `json:"history_only_limit"`
	Provider         string          `json:"provider"`
	RendererVersion  string          `json:"renderer_version"`
	MaxChars         int             `json:"max_chars"`
	Sources          []SessionSource `json:"sources"`
	Ranked           []SessionTerm   `json:"ranked"`
	Selected         []string        `json:"selected"`
	Omitted          []string        `json:"omitted"`
	Terms            []string        `json:"terms"`
	Rendered         string          `json:"rendered"`
	RenderOmitted    []string        `json:"render_omitted"`
}

var (
	markdownHeading = regexp.MustCompile(`^#{1,6}([\t ]|$)`)
	setextUnderline = regexp.MustCompile(`^(=+|-+)$`)
	markdownBullet  = regexp.MustCompile(`^(?:[-+*]|[0-9]{1,9}[.)])[\t ]+(?:\[[ xX]\][\t ]+)?`)
	markdownLink    = regexp.MustCompile(`!?\[([^\[\]]+)\]\([^)]*\)`)
	markdownItalic  = regexp.MustCompile(`(^|[\s(])_([^_]+)_([\s).,!?]|$)`)
)

func markdownTerm(term string) string {
	term = strings.TrimSpace(markdownBullet.ReplaceAllString(strings.TrimSpace(term), ""))
	term = markdownLink.ReplaceAllString(term, "$1")
	for _, marker := range []string{"**", "__", "~~", "`", "*"} {
		term = strings.ReplaceAll(term, marker, "")
	}
	return strings.TrimSpace(markdownItalic.ReplaceAllString(term, "${1}${2}${3}"))
}

var sessionFilename = regexp.MustCompile(`^([0-9]{4}) - .+\.md$`)
var sessionComment = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)
var sessionQuotes = strings.NewReplacer("’", "'", "‘", "'")

func sessionFold(s string) string {
	return strings.Map(func(r rune) rune {
		// Canonicalize Unicode simple-fold classes, including non-ASCII variants.
		key := unicode.ToLower(r)
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if lower := unicode.ToLower(f); lower < key {
				key = lower
			}
		}
		return key
	}, s)
}

func sessionKey(s string) string { return sessionFold(sessionText(s)) }

func sessionText(s string) string {
	s = sessionQuotes.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func sessionHeading(line string) (int, string) {
	if !markdownHeading.MatchString(line) {
		return 0, ""
	}
	text := strings.TrimLeft(line, "#")
	return len(line) - len(text), strings.TrimSpace(strings.TrimRight(strings.TrimSpace(text), "#"))
}

func sessionBody(text string) string {
	text = sessionComment.ReplaceAllString(text, " ")
	lines := strings.Split(text, "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return text
	}
	for i, line := range lines[1:] {
		if line = strings.TrimSpace(line); line == "---" || line == "..." {
			return strings.Join(lines[i+2:], "\n")
		}
	}
	return text
}

func castTerms(text string, add func(string, string, bool)) {
	pc, section := false, false
	for _, raw := range strings.Split(sessionBody(text), "\n") {
		line := strings.TrimSpace(raw)
		if markdownBullet.ReplaceAllString(line+" ", "") == "" {
			continue // Empty bullet, including a stripped comment placeholder.
		}
		if depth, name := sessionHeading(line); depth != 0 {
			if depth == 1 {
				// Match the speaker parser's H1 name convention without invoking its template creation.
				if !strings.HasPrefix(line, "# ") {
					continue
				}
				name = strings.TrimSpace(strings.TrimPrefix(line, "# "))
				key := sessionKey(name)
				pc = key != "cast" && key != "gm" && key != "game master" && key != ""
				section = false
				if pc {
					add(name, "cast", true)
				}
			} else if pc {
				section = associatedSection(strings.TrimSuffix(markdownTerm(name), ":"))
			}
			continue
		}
		if pc && !markdownBullet.MatchString(line) {
			if field, value, ok := strings.Cut(markdownTerm(line), ":"); ok {
				section = strings.TrimSpace(value) == "" && associatedSection(field)
			} else if line != "" {
				section = false
			}
		}
		if pc && section && markdownBullet.MatchString(line) {
			name := markdownTerm(line)
			for _, marker := range []string{"(", " - ", "–", "—"} {
				name, _, _ = strings.Cut(name, marker)
			}
			if !sessionMetadata(name) {
				add(strings.TrimSpace(name), "cast-associated", true)
			}
		}
	}
}

func associatedSection(name string) bool {
	switch sessionKey(name) {
	case "associated names", "familiars", "companions", "animal companions", "eidolons", "mounts":
		return true
	}
	return false
}

func sessionMetadata(line string) bool {
	key, _, found := strings.Cut(line, ":")
	if !found {
		return false
	}
	switch sessionKey(key) {
	case "discord", "player", "player name", "name", "gm", "game master", "tags", "aliases", "type", "status", "created", "updated":
		return true
	}
	return false
}

func glossaryTerms(text string, add func(string, string, bool)) {
	lines := strings.Split(sessionBody(text), "\n")
	pinned := false
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if markdownBullet.ReplaceAllString(line+" ", "") == "" {
			continue // Empty bullet, including a stripped comment placeholder.
		}
		if depth, name := sessionHeading(line); depth != 0 {
			if depth == 1 {
				pinned = sessionKey(name) == "pinned"
			}
			continue
		}
		if line == "" || setextUnderline.MatchString(line) || (i+1 < len(lines) && setextUnderline.MatchString(strings.TrimSpace(lines[i+1]))) {
			continue
		}
		term := markdownTerm(line)
		if sessionMetadata(term) {
			continue
		}
		reason := "glossary"
		if pinned {
			reason = "pinned"
		}
		add(term, reason, pinned)
	}
}

func readSessionSource(report *SessionReport, path string, optional bool) (string, error) {
	b, err := os.ReadFile(path)
	if optional && os.IsNotExist(err) {
		report.Sources = append(report.Sources, SessionSource{Path: path, Missing: true})
		return "", nil
	}
	if err != nil {
		return "", err
	}
	report.Sources = append(report.Sources, SessionSource{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(b))})
	return string(b), nil
}

// sessionMatches consumes longer overlapping terms before shorter ones, including repeated occurrences.
func sessionMatches(text string, terms []*sessionCandidate) map[*sessionCandidate]bool {
	text = sessionText(text)
	used := make([]bool, len(text))
	found := map[*sessionCandidate]bool{}
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || r == '_' }
	for _, t := range terms {
		for _, ix := range t.pattern.FindAllStringIndex(text, -1) {
			start, end := ix[0], ix[1]
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			after, _ := utf8.DecodeRuneInString(text[end:])
			// Ordinary lowercase usage is weak evidence without a dictionary. A capital
			// anywhere in a phrase allows proper names such as the Silver Hand.
			if word(before) || word(after) || !strings.ContainsFunc(text[start:end], unicode.IsUpper) {
				continue
			}
			overlap := false
			for _, b := range used[start:end] {
				if b {
					overlap = true
					break
				}
			}
			if overlap {
				continue
			}
			for i := start; i < end; i++ {
				used[i] = true
			}
			found[t] = true
		}
	}
	return found
}

func prepScores(text string, terms []*sessionCandidate) map[*sessionCandidate]int {
	// Keep the strongest section per term, not its number of occurrences.
	scores := map[*sessionCandidate]int{}
	weight := 3
	weights := [7]int{3}
	var section strings.Builder
	flush := func() {
		for t := range sessionMatches(section.String(), terms) {
			if weight > scores[t] {
				scores[t] = weight
			}
		}
		section.Reset()
	}
	for _, raw := range strings.Split(sessionBody(text), "\n") {
		if depth, name := sessionHeading(strings.TrimSpace(raw)); depth != 0 {
			flush()
			weight = weights[depth-1]
			if weight == 0 {
				weight = 3
			}
			switch sessionKey(name) {
			case "strong start":
				weight = 10
			case "important npcs", "fantastic locations":
				weight = 8
			case "relevant monsters":
				weight = 6
			default:
				// NPCs and locations can themselves be subheadings.
				if depth > 1 {
					section.WriteString(name)
					section.WriteByte('\n')
				}
			}
			for i := depth; i < len(weights); i++ {
				weights[i] = weight
			}
		} else {
			section.WriteString(raw)
			section.WriteByte('\n')
		}
	}
	flush()
	return scores
}

// SelectSession reads only campaign vocabulary, prior full session summaries and the target prep note.
func SelectSession(camp model.Campaign, session, limit int) (SessionReport, error) {
	r := SessionReport{Session: session, Limit: limit, HistoryOnlyLimit: 5, Provider: config.QwenProvider, RendererVersion: "qwen-context-v1", Sources: []SessionSource{}, Ranked: []SessionTerm{}, Selected: []string{}, Omitted: []string{}, Terms: []string{}, RenderOmitted: []string{}}
	if session < 1 || limit < 1 {
		return r, fmt.Errorf("session and glossary limit must be positive")
	}
	byKey := map[string]*sessionCandidate{}
	var required, candidates []*sessionCandidate
	add := func(name, reason string, must bool) {
		key := sessionKey(name)
		if key == "" {
			return
		}
		if prev := byKey[key]; prev != nil {
			if must && !prev.Required {
				prev.Required = true
				required = append(required, prev)
			}
			for _, existing := range prev.Reasons {
				if existing == reason {
					return
				}
			}
			prev.Reasons = append(prev.Reasons, reason)
			return
		}
		t := &sessionCandidate{SessionTerm: SessionTerm{Term: name, Required: must, Reasons: []string{reason}}, key: key, length: utf8.RuneCountInString(key)}
		byKey[key] = t
		if must {
			required = append(required, t)
		}
		candidates = append(candidates, t)
	}
	cast, err := readSessionSource(&r, camp.CharactersPath, false)
	if err != nil {
		return r, err
	}
	castTerms(cast, add)
	gloss, err := readSessionSource(&r, camp.GlossaryPath, true)
	if err != nil {
		return r, err
	}
	glossaryTerms(gloss, add)
	prepPath := filepath.Join(camp.Path, "Prep Notes", fmt.Sprintf("Session %d prep notes.md", session))
	prep, err := readSessionSource(&r, prepPath, true)
	if err != nil {
		return r, err
	}
	section := false
	for _, raw := range strings.Split(sessionBody(prep), "\n") {
		line := strings.TrimSpace(raw)
		if depth, name := sessionHeading(line); depth != 0 {
			section = depth == 2 && sessionKey(name) == "transcription names"
		} else if setextUnderline.MatchString(line) {
			section = false
		} else if section && markdownBullet.MatchString(line) {
			if t := byKey[sessionKey(markdownTerm(line))]; t != nil {
				add(t.Term, "prep-pinned", true)
			}
		}
	}
	if len(required) > limit {
		return r, fmt.Errorf("%d required glossary names exceed limit %d", len(required), limit)
	}

	// Longer phrases take precedence so e.g. Gate isn't inferred solely from Moon Gate.
	for _, t := range candidates {
		t.pattern, err = regexp.Compile(`(?i)` + regexp.QuoteMeta(t.key))
		if err != nil {
			return r, fmt.Errorf("glossary term %q: %w", t.Term, err)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.length != b.length {
			return a.length > b.length
		}
		return a.key < b.key
	})
	for t, weight := range prepScores(prep, candidates) {
		t.Score += weight
		t.prep = true
		t.Reasons = append(t.Reasons, fmt.Sprintf("prep +%d", weight))
	}

	historyPath := filepath.Join(camp.Path, "Session Notes")
	entries, err := os.ReadDir(historyPath)
	if os.IsNotExist(err) {
		r.Sources = append(r.Sources, SessionSource{Path: historyPath, Missing: true})
	} else if err != nil {
		return r, err
	}
	history := map[int]string{}
	var sessions []int
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		parts := sessionFilename.FindStringSubmatch(entry.Name())
		if parts == nil {
			continue
		}
		n, _ := strconv.Atoi(parts[1])
		if n < 1 || n >= session {
			continue
		}
		if prev := history[n]; prev != "" {
			return r, fmt.Errorf("ambiguous session %d summaries: %s and %s", n, prev, entry.Name())
		}
		history[n] = entry.Name()
		sessions = append(sessions, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sessions)))
	for i, n := range sessions {
		text, err := readSessionSource(&r, filepath.Join(historyPath, history[n]), false)
		if err != nil {
			return r, err
		}
		for t := range sessionMatches(sessionBody(text), candidates) {
			if i < 3 {
				weight := 8 >> i
				t.Score += weight
				t.recent++
				t.Reasons = append(t.Reasons, fmt.Sprintf("session %d +%d", n, weight))
			} else {
				t.older++
			}
		}
	}
	for _, t := range candidates {
		if t.recent >= 2 {
			t.Score += 4
			t.Reasons = append(t.Reasons, "multiple recent sessions +4")
		}
		if t.older >= 3 {
			t.Score += 3
			t.Reasons = append(t.Reasons, fmt.Sprintf("%d older sessions +3", t.older))
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		aCurrent, bCurrent := a.prep || a.recent > 0, b.prep || b.recent > 0
		if aCurrent != bCurrent {
			return aCurrent
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.key < b.key
	})
	for _, t := range required {
		r.Selected = append(r.Selected, t.Term)
		r.Ranked = append(r.Ranked, t.SessionTerm)
	}
	historyOnly := 0
	for _, t := range candidates {
		if t.Required {
			continue
		}
		olderOnly := !t.prep && t.recent == 0
		switch {
		case t.Score == 0:
			t.Omission = "no evidence"
		case olderOnly && historyOnly >= r.HistoryOnlyLimit:
			t.Omission = "history-only limit"
		case len(r.Selected) >= limit:
			t.Omission = "term limit"
		default:
			r.Selected = append(r.Selected, t.Term)
			if olderOnly {
				historyOnly++
			}
		}
		if t.Omission != "" {
			r.Omitted = append(r.Omitted, t.Term)
		}
		r.Ranked = append(r.Ranked, t.SessionTerm)
	}
	r.Terms = append(r.Terms, r.Selected...)
	r.Rendered = strings.Join(r.Terms, ", ")
	return r, nil
}
