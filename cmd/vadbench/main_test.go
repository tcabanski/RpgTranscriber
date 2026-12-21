package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReferenceCoverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "refs.json")
	if err := os.WriteFile(path, []byte(`[{"start":0.5,"end":1.5},{"start":2,"end":3}]`), 0600); err != nil {
		t.Fatal(err)
	}
	refs, err := readReferences(path, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got := compare([]span{{0, 1}, {3, 4}}, refs); got != (coverage{Windows: 2, Covered: 1, Fraction: .5, ExtraClips: 1}) {
		t.Fatalf("coverage=%+v", got)
	}
	if _, err := readReferences(path, 2); err == nil {
		t.Fatal("accepted reference past EOF")
	}
}
