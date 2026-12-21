package glossary

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/model"
)

func FormatList(chars []model.PromptName, entries []model.PromptName) string {
	var b strings.Builder
	b.WriteString("Cast.md H1 prompt names\n")
	for _, n := range chars {
		b.WriteString(fmt.Sprintf("%d: %s\n", n.Line, n.Name))
	}
	b.WriteString("\nGlossary.md prompt names\n")
	for _, n := range entries {
		b.WriteString(fmt.Sprintf("%d: %s\n", n.Line, n.Name))
	}
	return b.String()
}

func Add(path, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("--name cannot be empty")
	}
	if err := Ensure(path); err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s := strings.TrimRight(string(b), "\n") + "\n" + strings.TrimSpace(name) + "\n"
	return cache.AtomicWrite(path, []byte(s))
}

func Edit(path string, line int, name string) error { return mutate(path, line, name, false) }
func Delete(path string, line int) error            { return mutate(path, line, "", true) }

func mutate(path string, line int, name string, del bool) error {
	if line <= 1 {
		return fmt.Errorf("line %d cannot target the H1", line)
	}
	if !del && strings.TrimSpace(name) == "" {
		return fmt.Errorf("--name cannot be empty")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if line > len(lines) {
		return fmt.Errorf("line %s does not exist", strconv.Itoa(line))
	}
	if strings.HasPrefix(strings.TrimSpace(lines[line-1]), "# ") {
		return fmt.Errorf("cannot modify H1 title")
	}
	if strings.TrimSpace(lines[line-1]) == "" {
		return fmt.Errorf("line %d is not a glossary entry", line)
	}
	if del {
		lines = append(lines[:line-1], lines[line:]...)
	} else {
		lines[line-1] = strings.TrimSpace(name)
	}
	return cache.AtomicWrite(path, []byte(strings.Join(lines, "\n")+"\n"))
}
