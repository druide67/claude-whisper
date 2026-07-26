package msg

import (
	"strings"
	"testing"
	"time"
)

func TestNewID(t *testing.T) {
	got := NewID(1779996645, []byte{0xbe, 0x50, 0x63, 0x0d})
	want := "msg-1779996645-be50630d"
	if got != want {
		t.Errorf("NewID = %q, want %q", got, want)
	}
}

func TestFormatTimestamp(t *testing.T) {
	tm := time.Date(2026, 4, 3, 14, 0, 0, 0, time.UTC)
	if got := FormatTimestamp(tm); got != "2026-04-03T14:00:00Z" {
		t.Errorf("FormatTimestamp = %q", got)
	}
}

func TestMarshalSchema(t *testing.T) {
	m := &Message{
		ID: "msg-1-ab", From: "alice", To: "bob",
		Timestamp: "2026-04-03T14:00:00Z", Content: "hi",
		Priority: "normal", TTL: 3600, HopCount: 0,
	}
	b, err := Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	// Field order + presence, and no optional keys when empty.
	want := `{"id":"msg-1-ab","from":"alice","to":"bob","timestamp":"2026-04-03T14:00:00Z","content":"hi","priority":"normal","ttl":3600,"hop_count":0}` + "\n"
	if s != want {
		t.Errorf("Marshal mismatch:\n got=%s\nwant=%s", s, want)
	}
}

func TestMarshalOptionalFields(t *testing.T) {
	m := &Message{ID: "msg-1-ab", From: "a", To: "b", Timestamp: "t", Content: "c", Priority: "normal", TTL: 3600, HopCount: 2, Thread: "auth", InReplyTo: "msg-0-aa"}
	b, _ := Marshal(m)
	s := string(b)
	if !strings.Contains(s, `"thread":"auth"`) || !strings.Contains(s, `"in_reply_to":"msg-0-aa"`) {
		t.Errorf("optional fields missing: %s", s)
	}
}

// The sender's identity and the id-based target are part of the on-disk
// contract read by the menu-bar app and the VS Code extension: they must stay
// omitted when empty (so a message without them is byte-identical to the
// historical format) and survive a round-trip when set.
func TestMarshalSessionIdentityFields(t *testing.T) {
	bare := &Message{ID: "msg-1-ab", From: "a", To: "b", Timestamp: "t", Content: "c", Priority: "normal", TTL: 3600}
	b, _ := Marshal(bare)
	for _, field := range []string{"session_id", "from_session_id", "from_session"} {
		if strings.Contains(string(b), field) {
			t.Errorf("%s must be omitted when empty (historical format): %s", field, b)
		}
	}

	full := &Message{
		ID: "msg-1-ab", From: "a", To: "b", Timestamp: "t", Content: "c",
		Priority: "normal", TTL: 3600,
		SessionID: "11111111-2222-3333-4444-555555555555",
		Session:   "Some-Title",
		// A titled sender AND an untitled one must both round-trip: the id is
		// what makes every session addressable, the title is advisory.
		FromSessionID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		FromSession:   "Sender-Title",
	}
	b, _ = Marshal(full)
	got, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionID != full.SessionID || got.FromSessionID != full.FromSessionID ||
		got.FromSession != full.FromSession || got.Session != full.Session {
		t.Errorf("round-trip lost a session field: %+v", got)
	}
}

func TestTargetPrefersTheIdOverTheTitle(t *testing.T) {
	cases := []struct {
		name         string
		m            Message
		wantSID      string
		wantTargeted bool
	}{
		{"untargeted", Message{}, "", false},
		{"by title", Message{Session: "Mine"}, "", true},
		{"broadcast is not targeting one session", Message{Session: "*"}, "", false},
		// An id cannot collide, cannot be renamed, and exists for every
		// session — so it wins whenever both are present.
		{"id wins", Message{SessionID: "sid-1", Session: "Mine"}, "sid-1", true},
		{"id alone, untitled session", Message{SessionID: "sid-1"}, "sid-1", true},
	}
	for _, c := range cases {
		sid, _ := c.m.Target()
		if sid != c.wantSID {
			t.Errorf("%s: Target() sid = %q, want %q", c.name, sid, c.wantSID)
		}
		if c.m.IsTargeted() != c.wantTargeted {
			t.Errorf("%s: IsTargeted() = %v, want %v", c.name, c.m.IsTargeted(), c.wantTargeted)
		}
	}
}

func TestParseDefaults(t *testing.T) {
	// legacy/hand-written file without priority/ttl, plus an unknown field
	m, err := Parse([]byte(`{"id":"msg-1-ab","from":"a","to":"b","timestamp":"t","content":"c","legacy_extra":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Priority != "normal" || m.TTL != 3600 {
		t.Errorf("defaults not applied: priority=%q ttl=%d", m.Priority, m.TTL)
	}
}

func TestParseClampsHostileNumerics(t *testing.T) {
	// A crafted negative hop_count (e.g. via a transport deposit) must not
	// undermine loop detection; a negative ttl falls back to the default.
	m, err := Parse([]byte(`{"id":"msg-1-ab","from":"a","to":"b","timestamp":"t","content":"c","hop_count":-5,"ttl":-1}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.HopCount != 0 {
		t.Errorf("negative hop_count must clamp to 0, got %d", m.HopCount)
	}
	if m.TTL != 3600 {
		t.Errorf("negative ttl must clamp to default, got %d", m.TTL)
	}
}
