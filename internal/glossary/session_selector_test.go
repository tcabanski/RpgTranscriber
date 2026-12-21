package glossary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"rpg-transcriber/internal/model"
)

func TestSessionSelectorRenderingAndHistory(t *testing.T) {
	dir := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("Cast.md", "---\n# NotIncluded\n---\n# Cast\n# Sable\n## Animal Companions\n- **Étoile**—cat\n## Other\n- NotIncluded\nAssociated Names:\n- Fenn (familiar)\n- <!-- placeholder -->\nMounts:\n* B.R.O.D.I. - horse\nPlayer: PlayerName\n- NotIncluded\n# GM\nAssociated Names:\n- Excluded\n")
	write("Glossary.md", "---\n- Metadata\n---\n# Glossary\nAster\nBirch\nCedar\nD'Aro\nElm\nFir\nGrove\nOak\nOAK\nAmber\nBronze\nCopper\nDiamond\nEmerald\nFlint\nCommon Phrase\nFuture\n# Pinned\nSable\nPip\n<!-- placeholder\n- Fake\n-->\n")
	for _, path := range []string{"0001 - One.md", "0002 - Two.md", "0003 - Three.md"} {
		write("Session Notes/"+path, "Oak Amber Bronze Copper Diamond Emerald Flint")
	}
	write("Session Notes/0004 - Four.md", "Aster Birch Cedar D’Aro Elm Fir Grove")
	write("Session Notes/0005 - Five.md", "Aster Birch Cedar D’Aro Elm Fir Grove")
	write("Session Notes/0006 - Six.md", "---\nFuture\n---\nAster Birch Cedar D’Aro Elm Fir Grove common phrase")
	write("Prep Notes/Session 7 prep notes.md", "## Strong Start\n### Encounter\nOak\n")
	camp := model.Campaign{Path: dir, CharactersPath: filepath.Join(dir, "Cast.md"), GlossaryPath: filepath.Join(dir, "Glossary.md")}
	required := []string{"Sable", "Étoile", "Fenn", "B.R.O.D.I.", "Pip"}
	got, err := SelectSession(camp, 7, 35)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{}, required...), "Aster", "Birch", "Cedar", "D'Aro", "Elm", "Fir", "Grove", "Oak", "Amber", "Bronze", "Copper", "Diamond", "Emerald")
	if !reflect.DeepEqual(got.Selected, want) {
		t.Fatalf("selected %v", got.Selected)
	}
	if !reflect.DeepEqual(got.Terms, want) || len(got.RenderOmitted) != 0 || got.Rendered != strings.Join(want, ", ") {
		t.Fatalf("Qwen render: %+v", got)
	}
	for _, term := range got.Ranked {
		if term.Term == "Oak" && term.Score != 13 {
			t.Fatalf("Oak score = %d", term.Score)
		}
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var restored SessionReport
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, restored) {
		t.Fatalf("report does not round-trip")
	}
	if err := os.Remove(filepath.Join(dir, "Prep Notes/Session 7 prep notes.md")); err != nil {
		t.Fatal(err)
	}
	// A recent match with only two points still outranks older-only matches.
	write("Session Notes/0004 - Four.md", "Aster Birch Cedar D’Aro Elm Fir Grove Oak")
	got, err = SelectSession(camp, 7, 35)
	if err != nil || !reflect.DeepEqual(got.Selected, want) {
		t.Fatalf("without prep: %q, %v", got.Selected, err)
	}
	write("Session Notes/0006 - Duplicate.md", "Oak")
	if _, err := SelectSession(camp, 7, 35); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate session: %v", err)
	}
}
