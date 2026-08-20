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

// The incident this guard exists for (20/08/2026): a peer typed `whisper clean 0`
// meaning to tidy up, and erased 2862 archived messages plus 1555 audit lines
// across EVERY peer of the bus. Nothing asked for confirmation, and that machine
// had no Time Machine destination configured, so there was nothing to restore.
// The refusal must therefore leave the archive and the journals BYTE-IDENTICAL:
// a guard that still deletes something while printing an error is not a guard.
func TestCleanRefusesAWipeOfEverythingWithoutConsent(t *testing.T) {
	p := sandbox(t)
	if err := os.MkdirAll(p.Archive(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.State(), 0o700); err != nil {
		t.Fatal(err)
	}
	msg := filepath.Join(p.Archive(), "msg-1700000000-abcdef01.json")
	if err := os.WriteFile(msg, []byte(`{"id":"msg-1700000000-abcdef01"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Deliberately ancient: with a 0-day cutoff every one of these dies.
	old := time.Now().Add(-90 * 24 * time.Hour).UTC().Format(time.RFC3339)
	journal := filepath.Join(p.State(), "delivery.log")
	if err := os.WriteFile(journal, []byte(`{"ts":"`+old+`","peer":"alice"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(msg, time.Now().Add(-90*24*time.Hour), time.Now().Add(-90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	for _, arg := range []string{"0", "-1"} {
		if _, code := capture(t, "", func() int { return Clean([]string{arg}) }); code == 0 {
			t.Errorf("clean %s must FAIL loudly, got exit 0", arg)
		}
		if _, err := os.Stat(msg); err != nil {
			t.Fatalf("clean %s deleted an archived message despite refusing: %v", arg, err)
		}
		b, err := os.ReadFile(journal)
		if err != nil || !strings.Contains(string(b), "alice") {
			t.Fatalf("clean %s trimmed the audit trail despite refusing", arg)
		}
	}

	// Consent given: the same command must now do exactly what it says.
	if _, code := capture(t, "", func() int { return Clean([]string{"0", "--yes"}) }); code != 0 {
		t.Errorf("clean 0 --yes must proceed, got exit %d", code)
	}
	if _, err := os.Stat(msg); !os.IsNotExist(err) {
		t.Error("clean 0 --yes must remove the archived message")
	}
}

// `--yes` must never be mistaken for the day count. Before flags were parsed,
// the argument was fed to Atoi and anything unparseable silently became 7 —
// harmless there, but the same tolerance is what would turn a future
// `whisper clean --all` into a quiet full-retention run.
func TestCleanTreatsAFlagAsAFlagNotAsZeroDays(t *testing.T) {
	p := sandbox(t)
	if err := os.MkdirAll(p.Archive(), 0o700); err != nil {
		t.Fatal(err)
	}
	msg := filepath.Join(p.Archive(), "msg-1700000000-abcdef02.json")
	if err := os.WriteFile(msg, []byte(`{"id":"msg-1700000000-abcdef02"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Two days old: inside the 7-day default, outside a 0-day cutoff.
	two := time.Now().Add(-2 * 24 * time.Hour)
	if err := os.Chtimes(msg, two, two); err != nil {
		t.Fatal(err)
	}

	if _, code := capture(t, "", func() int { return Clean([]string{"--yes"}) }); code != 0 {
		t.Fatalf("clean --yes alone must run the default retention, got exit %d", code)
	}
	if _, err := os.Stat(msg); err != nil {
		t.Error("clean --yes must NOT be read as `clean 0 --yes`: a 2-day-old message survives 7-day retention")
	}
}
