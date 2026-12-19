package mcpserver

import (
	"testing"
	"time"
)

// TestSessionNoticeComesBackAfterTheRepeatInterval checks that the notice is given with the first
// successful result, not again before every has passed since it was last given, and again once it
// has, so an update offer the user put off returns.
func TestSessionNoticeComesBackAfterTheRepeatInterval(t *testing.T) {
	t.Parallel()

	const text = "An update to webtile-focus is available with bug fixes and new features."
	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	n := &sessionNotice{text: func() string { return text }, every: time.Hour, now: func() time.Time { return clock }}
	steps := []struct {
		advance time.Duration
		want    string
	}{
		{0, text},
		{time.Minute, ""},
		{58 * time.Minute, ""},
		{time.Minute, text},
		{30 * time.Minute, ""},
		{2 * time.Hour, text},
	}
	for i, step := range steps {
		clock = clock.Add(step.advance)
		if got := n.take(); got != step.want {
			t.Fatalf("step %d (+%v): take() = %q, want %q", i, step.advance, got, step.want)
		}
	}
}

// TestSessionNoticeWaitsForText checks that a session whose notice is not known yet gives it with
// the first successful result after it becomes known.
func TestSessionNoticeWaitsForText(t *testing.T) {
	t.Parallel()

	clock := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	text := ""
	n := &sessionNotice{text: func() string { return text }, every: time.Hour, now: func() time.Time { return clock }}
	if got := n.take(); got != "" {
		t.Fatalf("take() before the text is known = %q, want none", got)
	}
	text = "offer"
	clock = clock.Add(time.Minute)
	if got := n.take(); got != "offer" {
		t.Fatalf("take() once the text is known = %q, want the offer", got)
	}
}
