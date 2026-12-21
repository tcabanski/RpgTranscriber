package glossary

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadEntriesIgnoresH1AndAcceptsFlatList(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "Glossary.md")
	if err := os.WriteFile(good, []byte("# Glossary\n\nEmberwick\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadEntries(good)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "Emberwick" {
		t.Fatalf("entries=%v", entries)
	}
	flat := filepath.Join(dir, "Flat.md")
	if err := os.WriteFile(flat, []byte("Emberwick\nLarkmere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err = ReadEntries(flat)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[1].Name != "Larkmere" {
		t.Fatalf("entries=%v", entries)
	}
}
