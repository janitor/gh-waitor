package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNewActivity(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := func(id, kind, author string, minute int) event {
		return event{Kind: kind, Author: author, At: t0.Add(time.Duration(minute) * time.Minute), id: id}
	}
	ids := func(events []event) string {
		var k []string
		for _, e := range events {
			k = append(k, e.id)
		}
		return strings.Join(k, ",")
	}
	first := prActivity{Viewer: "me", State: "OPEN", Events: []event{ev("old", "comment", "alice", 3)}}
	base := newActivityBase(first)
	a := prActivity{Viewer: "me", State: "OPEN", Events: []event{
		ev("old", "comment", "alice", 3),
		ev("older", "comment", "alice", 2), // scrolled into view after a deletion
		ev("c1", "comment", "alice", 5),
		ev("mine", "comment", "me", 6),
		ev("t1", "thread comment", "bot", 1), // a reply in an old thread: its own list
		ev("draft-me", "converted to draft", "me", 8),
		ev("reopen-me", "reopened", "me", 8),
		ev("dequeued", "removed from merge queue", "me", 9),
	}}

	// Own comments and actions are left out, except a merge-queue removal.
	if k := ids(newActivity(a, &base, time.Time{})); k != "c1,t1,dequeued" {
		t.Errorf("events = %s", k)
	}
	// --since: no baseline, only events after it.
	if k := ids(newActivity(a, nil, t0.Add(4*time.Minute))); k != "c1,dequeued" {
		t.Errorf("since: events = %s", k)
	}
	// A close is reported by the state once the PR is closed.
	a.Events = []event{ev("close", "closed", "alice", 10)}
	if k := ids(newActivity(a, &base, time.Time{})); k != "close" {
		t.Errorf("open: events = %s", k)
	}
	a.State = "CLOSED"
	if k := ids(newActivity(a, &base, time.Time{})); k != "" {
		t.Errorf("closed: events = %s", k)
	}
}

// fakeChecks stands in for checkStep: each call takes the next state.
type fakeCheck struct {
	head, status string
	done         bool
	err          error
	completed    int // minute the check completed; 0 = pending
}

func fakeChecks(cr *result, states *[]fakeCheck) func(context.Context) (bool, time.Duration, error) {
	return func(context.Context) (bool, time.Duration, error) {
		s := (*states)[0]
		if len(*states) > 1 {
			*states = (*states)[1:]
		}
		if s.err != nil {
			return false, 0, s.err
		}
		c := check{Name: "build", State: statePending, key: "run|build"}
		if s.completed > 0 {
			at := time.Date(2026, 12, 1, 10, s.completed, 0, 0, time.UTC)
			c.CompletedAt, c.State = &at, map[string]string{"failed": stateFail}[s.status]
			if c.State == "" {
				c.State = statePass
			}
		}
		n := count([]check{c})
		*cr = result{HeadSHA: s.head, Status: s.status, Checks: []check{c}, Summary: &n}
		return s.done, 0, nil
	}
}

func runActivity(t *testing.T, o options, since time.Time, prs []prActivity, checks []fakeCheck) []string {
	t.Helper()
	var cr, res result
	step := watchActivity(prRef{Host: "github.com", Owner: "o", Repo: "r", Number: 1}, o, since, &res,
		func(string, ...any) {}, func(context.Context) (prActivity, error) {
			p := prs[0]
			if len(prs) > 1 {
				prs = prs[1:]
			}
			return p, nil
		}, fakeChecks(&cr, &checks), &cr)
	var got []string
	for i := 0; i < 6; i++ {
		done, _, err := step(context.Background())
		if err != nil {
			got = append(got, "error")
			continue
		}
		if done {
			for _, e := range res.Comments {
				got = append(got, e.Kind)
			}
			return got
		}
		got = append(got, "-")
	}
	return got
}

func TestWatchActivityChecks(t *testing.T) {
	open := []prActivity{{State: "OPEN", HeadSHA: "h1", Mergeable: "MERGEABLE"}}
	green := fakeCheck{head: "h1", status: "passed", done: true, completed: 1}
	cases := []struct {
		name   string
		o      options
		since  time.Time
		checks []fakeCheck
		want   string
	}{
		{"already green: not news", options{}, time.Time{}, []fakeCheck{green}, "- - - - - -"},
		{"--since does not make old checks news", options{}, time.Unix(1, 0), []fakeCheck{green}, "- - - - - -"},
		{"--sha wants the verdict it names", options{sha: "h1"}, time.Time{}, []fakeCheck{green}, "checks passed"},
		{"settle running out is not news", options{}, time.Time{},
			[]fakeCheck{{head: "h1", status: "passed", completed: 1}, green}, "- - - - - -"},
		{"a re-run on the same commit is", options{}, time.Time{},
			[]fakeCheck{green, {head: "h1"}, {head: "h1", status: "failed", done: true, completed: 9}}, "- - checks failed"},
		{"a new head is", options{}, time.Time{},
			[]fakeCheck{green, {head: "h2", status: "passed", done: true, completed: 5}}, "- checks passed"},
		{"no baseline while the reads disagree on the head", options{}, time.Time{},
			[]fakeCheck{{head: "h0", status: "passed", done: true, completed: 1}, green}, "- - - - - -"},
	}
	for _, c := range cases {
		if got := strings.Join(runActivity(t, c.o, c.since, open, c.checks), " "); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestWatchActivityState(t *testing.T) {
	pending := []fakeCheck{{head: "h1"}}
	pr := func(state, mergeable string, events ...event) prActivity {
		return prActivity{Viewer: "me", State: state, HeadSHA: "h1", Mergeable: mergeable, Events: events}
	}
	comment := event{Kind: "comment", Author: "alice", At: time.Unix(100, 0), id: "c1"}

	// Merged: at once, whatever --throttle says and even if checks fail.
	if got := runActivity(t, options{throttle: durFlag(time.Hour)}, time.Time{},
		[]prActivity{pr("MERGED", "UNKNOWN")}, []fakeCheck{{err: errors.New("boom")}}); strings.Join(got, " ") != "merged" {
		t.Errorf("merged: %v", got)
	}
	// A failed checks read does not lose a comment already read.
	if got := runActivity(t, options{}, time.Time{}, []prActivity{pr("OPEN", "MERGEABLE"), pr("OPEN", "MERGEABLE", comment)},
		[]fakeCheck{{head: "h1"}, {err: errors.New("boom")}}); strings.Join(got, " ") != "- comment" {
		t.Errorf("checks error: %v", got)
	}
	// Conflicts: only MERGEABLE -> CONFLICTING, across UNKNOWN.
	for name, seq := range map[string][]string{
		"- - - - - -":        {"UNKNOWN", "CONFLICTING"},
		"- - merge conflict": {"MERGEABLE", "UNKNOWN", "CONFLICTING"},
		"- - - - - - ":       {"CONFLICTING", "UNKNOWN", "CONFLICTING"},
	} {
		var prs []prActivity
		for _, m := range seq {
			prs = append(prs, pr("OPEN", m))
		}
		if got := strings.Join(runActivity(t, options{}, time.Time{}, prs, pending), " "); got != strings.TrimSpace(name) {
			t.Errorf("mergeable %v: %s, want %s", seq, got, name)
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
