package campaign

import (
	"errors"
	"os"
	"strings"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/model"
)

var ErrCharactersTemplateCreated = errors.New("Cast.md template created; fill it in before continuing")

const CharactersTemplate = "# Example Character Name\n\nDiscord: example_discord_handle\nName: Example Player Name\n\n# GM\n\nDiscord: example_gm_discord_handle\nName: Example GM Name\n"

func EnsureCharacters(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := cache.AtomicWrite(path, []byte(CharactersTemplate)); err != nil {
			return err
		}
		return ErrCharactersTemplateCreated
	}
	return nil
}

func ParseCharacters(path string) ([]model.Character, error) {
	if err := EnsureCharacters(path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	var out []model.Character
	cur := -1
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "# ") {
			name := strings.TrimSpace(strings.TrimPrefix(trim, "# "))
			if isCastTitle(name) {
				cur = -1
				continue
			}
			out = append(out, model.Character{PCName: name, IsGM: isGM(name), Line: i + 1})
			cur = len(out) - 1
			continue
		}
		if cur < 0 {
			continue
		}
		if v, ok := field(trim, "Discord:"); ok {
			out[cur].Discord = v
		}
		if v, ok := field(trim, "Name:"); ok {
			out[cur].Player = v
		}
		if out[cur].Player == "" {
			if v, ok := field(trim, "Player:"); ok {
				out[cur].Player = v
			}
		}
	}
	return out, nil
}

func isCastTitle(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "cast")
}

func isGM(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "gm", "game master":
		return true
	default:
		return false
	}
}

func field(line, key string) (string, bool) {
	if strings.HasPrefix(strings.ToLower(line), strings.ToLower(key)) {
		return strings.TrimSpace(line[len(key):]), true
	}
	return "", false
}
