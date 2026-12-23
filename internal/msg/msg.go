// Package msg defines the wire format of a whisper message. The JSON schema
// must stay identical to what the bash tooling wrote (bin/whisper-send) so the
// Swift menu-bar app and the VS Code extension keep parsing it unchanged.
package msg

import (
	"encoding/json"
	"fmt"
	"time"
)

// Message is one inbox item: inbox/<to>/msg-<epoch>-<hex>.json.
// Field order matches the historical jq output; thread/in_reply_to are omitted
// when empty. Unknown fields on read are ignored (forward-compatible).
type Message struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Timestamp string `json:"timestamp"`
	Content   string `json:"content"`
	Priority  string `json:"priority"`
	TTL       int    `json:"ttl"`
	HopCount  int    `json:"hop_count"`
	Thread    string `json:"thread,omitempty"`
	InReplyTo string `json:"in_reply_to,omitempty"`
	// Session optionally routes the message to ONE session of the recipient
	// peer, addressed by its user-set title ("*" = every live session).
	// Absent = classic peer-level delivery. Pre-existing consumers ignore it.
	Session string `json:"session,omitempty"`
	// SessionID routes to ONE session by its session id instead of its title.
	// Titles are optional — measured 26/07/2026: of the peers carrying the most
	// waiting time, several run title-less sessions, which `session` can never
	// address. An id is always there, so this is the only field that makes every
	// session reachable. Both may be set; the id wins, being unambiguous.
	SessionID string `json:"session_id,omitempty"`

	// --- who is speaking (the reply path) ---------------------------------
	//
	// Until 26/07/2026 a message said which peer wrote it but never which
	// SESSION, so a recipient could not answer the conversation that had asked.
	// Measured that day: 0 of 289 messages received by the busiest peer carried
	// any session field, and two sessions of one peer issued contradictory
	// production orders to the same recipient within 20 minutes. One of them
	// had resorted to writing its own identity in the message BODY, by hand,
	// for want of a field.
	//
	// Filled automatically by `send`, never by a flag: a flag must change a
	// default, not be required to obtain the expected behaviour.

	// FromSessionID is the sender's session id (CLAUDE_CODE_SESSION_ID, which
	// equals the session_id the hook receives — verified 26/07/2026). Empty
	// when sent outside a session (cron, CLI, transport deposit).
	FromSessionID string `json:"from_session_id,omitempty"`
	// FromSession is the sender's session title, for humans and for logs. It
	// may legitimately be empty (an untitled session is still addressable via
	// FromSessionID) and is advisory only: never route on it alone.
	FromSession string `json:"from_session,omitempty"`

	// ReturnedBy is RESERVED, and nothing in this binary reads or writes it.
	//
	// It was introduced with a `whisper return` verb (a session handing back
	// mail meant for another conversation of the same project) that the
	// 27/07/2026 review withdrew: resurrecting a message from the GLOBAL archive
	// on an id alone let a session that had never received it put it back in the
	// inbox, and the one that had already acted on it got it a second time — a
	// twice-executed instruction is the exact failure that produced contradictory
	// production orders on 26/07.
	//
	// The field survives the verb so that a message written by that short-lived
	// version still round-trips through Parse/Marshal unchanged. Delivery ignores
	// it, and spoolDeposit refuses a deposit that carries one: a list of session
	// ids that suppresses a delivery is a field only a reader may ever write, and
	// there is no reader writing it any more.
	ReturnedBy []string `json:"returned_by,omitempty"`

	// Broadcast marks an announcement sent to every peer, the only kind that
	// `broadcast --replace` may retire.
	Broadcast bool `json:"broadcast,omitempty"`
	// Expires is the end date of an announcement (RFC 3339). Past it, the
	// message is archived instead of rendered. Unlike TTL, it is honoured.
	Expires string `json:"expires,omitempty"`
}

// Expired reports whether an announcement carries an end date that has passed;
// a message to one peer never expires. An
// unreadable date never expires: showing it late beats losing it.
func (m *Message) Expired(now time.Time) bool {
	t, err := time.Parse(time.RFC3339, m.Expires)
	return err == nil && m.Broadcast && now.After(t)
}

// Target reports which single session this message is addressed to, and how.
// The id wins over the title: it cannot collide, cannot be renamed, and exists
// for every session. "*" stays a title-space broadcast.
func (m *Message) Target() (sid, title string) {
	return m.SessionID, m.Session
}

// IsTargeted reports whether the message is aimed at one specific session
// (by id or by title), as opposed to peer-level consume-once or "*".
func (m *Message) IsTargeted() bool {
	return m.SessionID != "" || (m.Session != "" && m.Session != "*")
}

// TimestampFormat is the ISO-8601 UTC layout used for the timestamp field.
const TimestampFormat = "2006-01-02T15:04:05Z"

// NewID builds the canonical id msg-<epoch>-<hex> from an epoch (seconds) and
// raw random bytes (rendered lowercase hex). Kept pure for testability.
func NewID(epoch int64, rnd []byte) string {
	return fmt.Sprintf("msg-%d-%x", epoch, rnd)
}

// FormatTimestamp renders t as the canonical ISO-8601 UTC string.
func FormatTimestamp(t time.Time) string { return t.UTC().Format(TimestampFormat) }

// Marshal serializes a message as compact JSON with a trailing newline. The
// existing consumers are whitespace-agnostic JSON parsers, so compact is fine.
func Marshal(m *Message) ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Parse decodes a message file. Missing priority/ttl default to the canonical
// values so hand-written or legacy files stay well-formed. Out-of-range
// numerics are clamped: a negative hop_count (e.g. crafted via the transport
// deposit) would undermine loop detection, never trust it.
func Parse(b []byte) (*Message, error) {
	var m Message
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Priority == "" {
		m.Priority = "normal"
	}
	if m.TTL <= 0 {
		m.TTL = 3600
	}
	if m.HopCount < 0 {
		m.HopCount = 0
	}
	return &m, nil
}
