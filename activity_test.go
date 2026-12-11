package main

import (
	"strings"
	"testing"
	"time"
)

func TestNewActivity(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := func(id, kind, author string, minute int) event {
		return event{Kind: kind, Author: author, At: t0.Add(time.Duration(minute) * time.Minute), id: id}
	}
	a := prActivity{Viewer: "me", State: "OPEN", Mergeable: "MERGEABLE", HeadSHA: "abc", Events: []event{
		ev("old", "comment", "alice", 1),
		ev("c1", "comment", "alice", 5),
		ev("mine", "comment", "me", 6),
		ev("t1", "thread comment", "bot", 7),
		ev("draft-me", "converted to draft", "me", 8),
		ev("dequeued", "removed from merge queue", "me", 9),
	}}
	kinds := func(events []event) string {
		var k []string
		for _, e := range events {
			k = append(k, e.id)
		}
		return strings.Join(k, ",")
	}

	// Own comments and actions are left out, except a merge-queue removal;
	// what was there on the first poll is ignored.
	got := newActivity(a, "MERGEABLE", map[string]bool{"old": true}, time.Time{})
	if k := kinds(got); k != "c1,t1,dequeued" {
		t.Errorf("events = %s", k)
	}
	// --since: only events after it.
	if k := kinds(newActivity(a, "MERGEABLE", map[string]bool{}, t0.Add(6*time.Minute))); k != "t1,dequeued" {
		t.Errorf("since: events = %s", k)
	}

	a.Events = nil
	a.Mergeable = "CONFLICTING"
	for prev, want := range map[string]string{"": "", "CONFLICTING": "", "MERGEABLE": "conflict@abc", "UNKNOWN": "conflict@abc"} {
		if k := kinds(newActivity(a, prev, nil, time.Time{})); k != want {
			t.Errorf("conflict after %q: events = %q, want %q", prev, k, want)
		}
	}

	// A PR that is not open ends the wait, also when it already was.
	a.Mergeable = "UNKNOWN"
	for _, state := range []string{"MERGED", "CLOSED"} {
		a.State = state
		if k := kinds(newActivity(a, "UNKNOWN", nil, time.Time{})); k != strings.ToLower(state) {
			t.Errorf("state %s: events = %q", state, k)
		}
	}
}

func TestConversationEvents(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	user := &authorNode{Login: "alice"}
	list := func(n ...activityNode) *struct{ Nodes []activityNode } { return &struct{ Nodes []activityNode }{n} }
	got := conversationEvents(
		list(activityNode{ID: "c", Body: "hi", CreatedAt: now, Author: user}),
		list(
			activityNode{ID: "r1", State: "APPROVED", SubmittedAt: &now, Author: user},
			activityNode{ID: "r2", State: "COMMENTED", Body: " ", SubmittedAt: &now, Author: user}, // a thread reply
			activityNode{ID: "r3", State: "COMMENTED", Body: "looks odd", SubmittedAt: &now, Author: user},
			activityNode{ID: "r4", State: "PENDING", Author: user}, // an unsubmitted draft
		),
		list(
			activityNode{Typename: "RemovedFromMergeQueueEvent", ID: "q", Reason: "failed checks", CreatedAt: now},
			activityNode{Typename: "ConvertToDraftEvent", ID: "d", CreatedAt: now, Actor: user},
			activityNode{Typename: "SomethingElse", ID: "x", CreatedAt: now},
		),
	)
	var k []string
	for _, e := range got {
		k = append(k, e.id+"="+e.Kind+"/"+e.Author)
	}
	want := "c=comment/alice r1=review/alice r3=review/alice q=removed from merge queue/ d=converted to draft/alice"
	if strings.Join(k, " ") != want {
		t.Errorf("events = %s\nwant      %s", strings.Join(k, " "), want)
	}
	if got[3].Body != "reason: failed checks" {
		t.Errorf("queue removal body = %q", got[3].Body)
	}
}

func TestActivityFlags(t *testing.T) {
	for _, args := range [][]string{
		{"1", "-R", "o/r", "--activity", "--ready"},
		{"1", "-R", "o/r", "--activity", "--merged"},
		{"1", "-R", "o/r", "--activity", "--comment-from=a"},
		{"1", "-R", "o/r", "--activity", "--review"},
		{"1", "-R", "o/r", "--activity", "build"},
		{"1", "-R", "o/r", "--activity", "--fail-fast"},
	} {
		if code := run(args); code != exitError {
			t.Errorf("run(%q) = %d, want %d", args, code, exitError)
		}
	}
}

func TestFormatEventWithoutAuthorOrTime(t *testing.T) {
	out := formatEvents([]event{{Kind: "merge conflict", Body: "the branch conflicts with its base", URL: "u"},
		{Kind: "thread comment", Author: "bob", Thread: "T1", Resolved: true, At: time.Unix(0, 0)}})
	for _, want := range []string{"--- merge conflict · 0001-01-01T00:00:00Z · u\n", "| the branch conflicts", "thread T1 (resolved)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
