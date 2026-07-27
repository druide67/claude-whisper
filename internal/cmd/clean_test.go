package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The journals carry SESSION TITLES — wording the user typed on their own
// conversations. Nothing purged them: they grew forever, holding that wording
// long after the messages they describe had been cleaned away. Retention now
// follows the mail.
func TestCleanTrimsTheJournalsAlongWithTheArchive(t *testing.T) {
	p := sandbox(t)
	if err := os.MkdirAll(p.State(), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	recent := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339)
	path := filepath.Join(p.State(), "delivery.log")
	lines := `{"ts":"` + old + `","peer":"alice","title":"Private wording"}
{"ts":"` + recent + `","peer":"bob","title":"Still relevant"}
not json at all
{"peer":"carol","title":"no timestamp"}
`
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	capture(t, "", func() int { return Clean([]string{"7"}) })

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if strings.Contains(s, "Private wording") {
		t.Error("a journal line older than the retention window must go, titles and all")
	}
	if !strings.Contains(s, "Still relevant") {
		t.Error("a recent line must survive")
	}
	// Undatable lines are kept rather than guessed away: an audit trail that
	// eats what it cannot parse is worse than one that grows.
	if !strings.Contains(s, "not json at all") || !strings.Contains(s, "no timestamp") {
		t.Errorf("undatable lines must be kept, got:\n%s", s)
	}
}

func TestCleanLeavesAJournalItCannotDateAlone(t *testing.T) {
	p := sandbox(t)
	if err := os.MkdirAll(p.State(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.State(), "wake.log")
	const body = "{\"sid\":\"x\",\"peer\":\"alice\"}\n{\"sid\":\"y\",\"peer\":\"bob\"}\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	capture(t, "", func() int { return Clean([]string{"0"}) })

	got, _ := os.ReadFile(path)
	if string(got) != body {
		t.Errorf("nothing datable, nothing to drop — the file must be untouched:\n%s", got)
	}
}
