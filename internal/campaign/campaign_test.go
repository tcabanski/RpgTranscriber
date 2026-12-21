package campaign

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"rpg-transcriber/internal/config"
)

func testConfig(root string) config.Config {
	return config.Config{ObsidianVaultPath: root, CampaignsDir: "RPG/Campaigns", CharactersFileName: "Cast.md", GlossaryFileName: "Glossary.md", CampaignMatchMinScore: 0.70, RequireExactDayNumber: true}
}

func makeCampaign(t *testing.T, root, name string) string {
	t.Helper()
	p := filepath.Join(root, "RPG", "Campaigns", name)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMatchRequiresExactDayNumberAndFuzzyTitle(t *testing.T) {
	root := t.TempDir()
	makeCampaign(t, root, "1 Monday - Copper Lantern at Dusk")
	makeCampaign(t, root, "3 Wednesday - Amber Crossing")
	makeCampaign(t, root, "7a Sunday - Glass Harbor")
	cfg := testConfig(root)
	c, err := Match(cfg, "1 Copper Lantern")
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "Copper Lantern at Dusk" {
		t.Fatalf("matched %q", c.Title)
	}
	if _, err := Match(cfg, "2 Amber Crossing"); err == nil {
		t.Fatalf("expected day mismatch failure")
	}
	c, err = Match(cfg, "7a Glass Harbor")
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "Glass Harbor" {
		t.Fatalf("matched %q", c.Title)
	}
}

func TestCharactersTemplateCreatedWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Cast.md")
	err := EnsureCharacters(path)
	if !errors.Is(err, ErrCharactersTemplateCreated) {
		t.Fatalf("err=%v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != CharactersTemplate {
		t.Fatalf("template mismatch: %q", string(b))
	}
}
