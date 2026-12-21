package transcribe

import (
	"encoding/binary"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var qwenWord = regexp.MustCompile(`[\p{L}\p{M}\p{N}]+(?:['’][\p{L}\p{M}\p{N}]+)*`)

// ponytail: conservative lexical checks, not a language model or speech detector.
// Tune against reviewed clips before adding more automatic quarantine rules.
func qwenSuspicion(text, prompt string, duration time.Duration, quiet bool) (string, bool) {
	lower := strings.ToLower(text)
	words := qwenWord.FindAllString(lower, -1)
	extreme := len(words) >= 16 && float64(len(words)) > 16*duration.Seconds()
	// Inspect runs anywhere, but never compact across whitespace-separated tokens.
	wordLoop := qwenRepeated(words, 12, 12)
	compactLoop := false
	counts := make(map[string]int)
	for _, word := range words {
		counts[word]++
	}
	for _, token := range strings.Fields(lower) {
		if len(token) < 24 {
			continue
		}
		compact := []rune(strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) {
				return r
			}
			return -1
		}, token))
		if qwenRepeated(compact, 64, 24) {
			compactLoop = true
			for _, word := range qwenWord.FindAllString(token, -1) {
				delete(counts, word)
			}
		}
	}
	if wordLoop || compactLoop || (len(words) == 0 && qwenRepeated([]rune(strings.TrimSpace(text)), 12, 32)) {
		// Words in a word loop occur multiple times; compact loops are excluded above.
		// Preserve possible real speech when at least three other words stand alone.
		unique := 0
		for _, count := range counts {
			if count == 1 {
				unique++
			}
		}
		// Short spoken loops (e.g. chants) still warrant a retry, not automatic quarantine.
		plausible := wordLoop && !compactLoop && !quiet && len(words) <= 32 &&
			float64(len(words)) <= 8*duration.Seconds() && float64(utf8.RuneCountInString(strings.TrimSpace(text))) <= 40*duration.Seconds()
		return "repeated_text", extreme || unique < 3 && !plausible
	}
	var reasons []string
	dense := len(words) >= 8 && float64(len(words)) > 8*duration.Seconds()
	if dense {
		reasons = append(reasons, "implausible_word_density")
	}
	if quiet && len(words) >= 4 {
		reasons = append(reasons, "quiet_speech")
	}
	// Match whole glossary terms inside prose, not substrings of common words.
	// One ordinary name mention is not evidence of hallucination by itself.
	spoken := " " + strings.Join(words, " ") + " "
	hits := map[string]bool{}
	for _, term := range strings.FieldsFunc(prompt, func(r rune) bool { return strings.ContainsRune(",;，、\n", r) }) {
		term = strings.Join(qwenWord.FindAllString(strings.ToLower(term), -1), " ")
		if term != "" && strings.Contains(spoken, " "+term+" ") {
			hits[term] = true
		}
	}
	seeded := len(words) >= 5 && len(hits) > 0 && (dense || quiet || (len(hits) >= 2 && len(words) >= 7))
	if seeded {
		reasons = append(reasons, "glossary_seeded_speech")
	}
	return strings.Join(reasons, ","), extreme || dense && quiet && seeded
}

// Fast near-complete recitations can reorder terms or drop a few words.
func qwenGlossaryCopy(text, prompt string, duration time.Duration) bool {
	words := func(s string) []string {
		return qwenWord.FindAllString(strings.ToLower(strings.ReplaceAll(s, "’", "'")), -1)
	}
	spoken := words(text)
	if len(spoken) < 8 || float64(len(spoken)) <= 8*duration.Seconds() {
		return false
	}
	counts := map[string]int{}
	terms, total := 0, 0
	for _, term := range strings.FieldsFunc(prompt, func(r rune) bool { return strings.ContainsRune(",;，、\n", r) }) {
		parts := words(term)
		if len(parts) == 0 {
			continue
		}
		terms++
		total += len(parts)
		for _, word := range parts {
			counts[word]++
		}
	}
	if terms < 3 {
		return false
	}
	matched := 0
	for _, word := range spoken {
		if counts[word] > 0 {
			counts[word]--
			matched++
		} else if word == "no" || word == "not" || word == "never" || word == "without" || word == "cannot" || strings.HasSuffix(word, "n't") {
			// An added negation can change the meaning of an otherwise matching list.
			return false
		}
	}
	return 10*matched >= 9*total && 10*matched >= 9*len(spoken)
}

// A streak of equal elements at a fixed distance identifies a periodic run.
// Require many copies and a substantial span; ordinary emphasis stays intact.
func qwenRepeated[T comparable](items []T, maxPeriod, minSpan int) bool {
	for period := 1; period <= min(maxPeriod, len(items)/4); period++ {
		copies := 5
		if period <= 2 {
			copies = 8
		}
		need := max(minSpan, period*copies) - period
		streak := 0
		for i := period; i < len(items); i++ {
			if items[i] != items[i-period] {
				streak = 0
				continue
			}
			streak++
			if streak >= need {
				return true
			}
		}
	}
	return false
}

// Read the bytes actually posted, not optional track-relative level metadata.
// Invalid/unsupported RIFF is unknown, never evidence of quiet speech.
func qwenWAVRMS(wav []byte) *float64 {
	le := binary.LittleEndian
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || uint64(le.Uint32(wav[4:8]))+8 != uint64(len(wav)) {
		return nil
	}
	var format bool
	var pcm []byte
	for wav = wav[12:]; len(wav) > 0; {
		if len(wav) < 8 {
			return nil
		}
		size := uint64(le.Uint32(wav[4:8]))
		padded := size + size%2
		if padded > uint64(len(wav)-8) {
			return nil
		}
		chunk := wav[8 : 8+int(size)]
		switch string(wav[:4]) {
		case "fmt ":
			if format || len(chunk) < 16 || le.Uint16(chunk[:2]) != 1 || le.Uint16(chunk[2:4]) != 1 || le.Uint16(chunk[12:14]) != 2 || le.Uint16(chunk[14:16]) != 16 {
				return nil
			}
			rate := le.Uint32(chunk[4:8])
			if rate == 0 || uint64(le.Uint32(chunk[8:12])) != 2*uint64(rate) {
				return nil
			}
			format = true
		case "data":
			if !format || pcm != nil || len(chunk) == 0 || len(chunk)%2 != 0 {
				return nil
			}
			pcm = chunk
		}
		wav = wav[8+int(padded):]
	}
	if pcm == nil {
		return nil
	}
	var squares float64
	for i := 0; i < len(pcm); i += 2 {
		x := float64(int16(le.Uint16(pcm[i:])))
		squares += x * x
	}
	rms := math.Sqrt(squares / float64(len(pcm)/2))
	return &rms
}
