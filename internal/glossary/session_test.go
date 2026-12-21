package glossary

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"rpg-transcriber/internal/model"
)

func TestSessionGlossary(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("Cast.md", "# Cast\n# Aster\nDiscord: ignored\n**Familiars:**\n- **Pip** (owl)\n# GM\n## Mounts\n- Excluded\n")
	write("Glossary.md", "# Glossary\n- **Moon Gate**\n- moon   gate\n- Gate\n- Élan\n- Apple\n- Future\n# Pinned\n- Sable\n")
	write("Session Notes/0001 - First.md", "Moon Gate and Élan. apple.")
	write("Session Notes/0002 - Second.md", "Moon Gate and Moon Gate. Élanish.")
	write("Session Notes/0003 - Third.md", "Future Gate")
	write("Session Notes/0002a - Variant.md", "Future Gate")
	write("Prep Notes/Session 3 prep notes.md", "## Strong Start\nMoon Gate\n## Relevant Monsters\nÉlan\n")
	camp := model.Campaign{Path: dir, CharactersPath: filepath.Join(dir, "Cast.md"), GlossaryPath: filepath.Join(dir, "Glossary.md")}
	got, err := SelectSession(camp, 3, 35)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Aster", "Pip", "Sable", "Moon Gate", "Élan"}; !reflect.DeepEqual(got.Selected, want) {
		t.Fatalf("selected %q, want %q", got.Selected, want)
	}
	if _, err := SelectSession(camp, 3, 2); err == nil {
		t.Fatal("required names silently dropped")
	}

	write("Glossary.md", "# Glossary\n- Moon Gate\n- Élan Reach\n- O’Malley\n- Merchant\n- Hidden\n- Future\n# Pinned\n- Sable\n")
	write("Prep Notes/Session 3 prep notes.md", `## Strong Start
Moon Gate
## Transcription Names
- **élan reach**
- [O'Malley](npc.md)
- Élan Reach
- Sable
- Unknown
- Moon Gate (location)
Future
<!--
- Hidden
## Transcription Names
-->
### Merchants
- Merchant
## Other
- Future
<!-- ## Transcription Names -->
- Hidden
`)
	got, err = SelectSession(camp, 3, 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Aster", "Pip", "Sable", "Élan Reach", "O’Malley"}; !reflect.DeepEqual(got.Selected, want) {
		t.Fatalf("selected %q, want %q", got.Selected, want)
	}
	for _, term := range got.Ranked {
		want := slices.Contains([]string{"Sable", "Élan Reach", "O’Malley"}, term.Term)
		if slices.Contains(term.Reasons, "prep-pinned") != want {
			t.Errorf("unexpected prep pin evidence: %+v", term)
		}
		if term.Required != slices.Contains(got.Selected, term.Term) {
			t.Errorf("unexpected required status: %+v", term)
		}
		if term.Term == "Unknown" {
			t.Fatal("unknown name added to glossary")
		}
	}
	if _, err := SelectSession(camp, 3, 4); err == nil {
		t.Fatal("prep pins silently dropped by term limit")
	}
	got, err = SelectSession(camp, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Aster", "Pip", "Sable"}; !reflect.DeepEqual(got.Selected, want) {
		t.Fatalf("other session selected %q, want %q", got.Selected, want)
	}
}
