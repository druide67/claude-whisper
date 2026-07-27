package main

import "testing"

// argv[0] dispatch: a symlink named whisper-<cmd> behaves as `whisper <cmd>`.
func TestArgv0Dispatch(t *testing.T) {
	t.Setenv("WHISPER_DIR", t.TempDir())
	// whisper-list with an empty registry: reaches List (exit 0, "no peers"),
	// proving the name was translated into a subcommand.
	if code := run("/usr/local/bin/whisper-list", nil); code != 0 {
		t.Errorf("whisper-list dispatch failed (exit %d)", code)
	}
	// unknown legacy name → usage error, not a crash
	if code := run("whisper-nope", nil); code != 1 {
		t.Errorf("unknown whisper-* name should exit 1, got %d", code)
	}
	// plain binary name still requires a subcommand
	if code := run("whisper", nil); code != 1 {
		t.Errorf("bare invocation should exit 1, got %d", code)
	}
}

// The `return` verb was withdrawn by the 27/07/2026 review: it resurrected an
// already-delivered message from the GLOBAL archive on an id alone, so a session
// that had never received it could put it back in the inbox and the session that
// had already acted on it got it a second time. No dispatch entry, and none via
// the argv[0] symlink either — the dispatch map is the only door.
func TestReturnVerbIsGone(t *testing.T) {
	t.Setenv("WHISPER_DIR", t.TempDir())
	if code := run("whisper", []string{"return", "msg-1000-ab01", "not mine"}); code != 1 {
		t.Errorf("`whisper return` must be an unknown command, got exit %d", code)
	}
	if code := run("/usr/local/bin/whisper-return", []string{"msg-1000-ab01"}); code != 1 {
		t.Errorf("the argv[0] form must be unknown too, got exit %d", code)
	}
}
