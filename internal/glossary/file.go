package glossary

import (
	"fmt"
	"os"
	"strings"

	"rpg-transcriber/internal/model"
)

func Ensure(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return os.WriteFile(path, []byte("# Glossary\n\n"), 0o644)
	}
	return nil
}

func ReadEntries(path string) ([]model.PromptName, error) {
	if err := Ensure(path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	foundH1 := false
	var out []model.PromptName
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if !foundH1 {
			if trim == "" {
				continue
			}
			if strings.HasPrefix(trim, "# ") {
				foundH1 = true
				continue
			}
			out = append(out, model.PromptName{Name: trim, Source: "glossary-md", Line: i + 1})
			continue
		}
		if trim != "" {
			out = append(out, model.PromptName{Name: trim, Source: "glossary-md", Line: i + 1})
		}
	}
	if !foundH1 && len(out) == 0 {
		return nil, fmt.Errorf("%s must start with an H1 title", path)
	}
	return out, nil
}

func CharacterNames(chars []model.Character) []model.PromptName {
	out := make([]model.PromptName, 0, len(chars))
	for _, ch := range chars {
		if strings.TrimSpace(ch.PCName) != "" && !ch.IsGM {
			out = append(out, model.PromptName{Name: ch.PCName, Source: "cast-h1", Line: ch.Line})
		}
	}
	return out
}
