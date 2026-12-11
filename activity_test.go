package main

import (
	"context"
	"errors"
	"fmt"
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
		{Kind: "thread comment", Author: "bot", At: t0.Add(time.Minute), Thread: "T9", id: "t1"}, // its own list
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
	// Each thread is its own list: an older comment in another thread counts.
	threads := newActivityBase(prActivity{Events: []event{{Kind: "thread comment", Thread: "A", At: t0.Add(9 * time.Minute), id: "a1"}}})
	a.Events = []event{{Kind: "thread comment", Author: "bob", Thread: "B", At: t0.Add(time.Minute), id: "b1"}}
	if k := ids(newActivity(a, &threads, time.Time{})); k != "b1" {
		t.Errorf("other thread: events = %s", k)
	}
	// A new comment in the same second as the newest known one counts.
	a.Events = []event{ev("old", "comment", "alice", 3), ev("tie", "comment", "bob", 3)}
	if k := ids(newActivity(a, &base, time.Time{})); k != "tie" {
		t.Errorf("same second: events = %s", k)
	}
	// The close that made the PR closed is reported by its state; an earlier
	// one, before a reopen, is an event of its own.
	a.Events = []event{ev("close1", "closed", "alice", 10), ev("close2", "closed", "alice", 12)}
	if k := ids(newActivity(a, &base, time.Time{})); k != "close1,close2" {
		t.Errorf("open: events = %s", k)
	}
	a.State = "CLOSED"
	if k := ids(newActivity(a, &base, time.Time{})); k != "close1" {
		t.Errorf("closed: events = %s", k)
	}
	// GitHub records a close with a merge; one followed by a reopen is history.
	a.State = "MERGED"
	a.Events = []event{ev("close1", "closed", "alice", 10), ev("reopen", "reopened", "alice", 11),
		ev("close2", "closed", "alice", 12)}
	if k := ids(newActivity(a, &base, time.Time{})); k != "close1,reopen" {
		t.Errorf("merged: events = %s", k)
	}
	a.Events = a.Events[:2]
	if k := ids(newActivity(a, &base, time.Time{})); k != "close1,reopen" {
		t.Errorf("merged without its own close: events = %s", k)
	}
	// In the same second, the timeline order decides.
	a.Events = []event{ev("close1", "closed", "alice", 10), ev("reopen", "reopened", "alice", 10)}
	if k := ids(newActivity(a, &base, time.Time{})); k != "close1,reopen" {
		t.Errorf("same-second reopen: events = %s", k)
	}
}

func mk(name, state string, minute int, running bool) check {
	c := check{Name: name, State: state, key: "run|" + name, suiteActive: running, attempt: fmt.Sprint(name, minute)}
	if state != statePending {
		at := time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC)
		c.CompletedAt = &at
	}
	return c
}

// fakeCheck is one answer of the checks read.
type fakeCheck struct {
	head, status string
	done         bool
	err          error
	checks       []check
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
		n := count(s.checks)
		*cr = result{HeadSHA: s.head, Status: s.status, Checks: s.checks, Summary: &n}
		return s.done, 0, nil
	}
}

func runActivity(t *testing.T, o options, since time.Time, prs []prActivity, checks []fakeCheck) []string {
	t.Helper()
	got, _ := runActivityResult(t, o, since, prs, checks)
	return got
}

func runActivityResult(t *testing.T, o options, since time.Time, prs []prActivity, checks []fakeCheck) ([]string, result) {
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
			return got, res
		}
		got = append(got, "-")
	}
	return got, res
}

func heads(hs ...string) []prActivity {
	var out []prActivity
	for _, h := range hs {
		out = append(out, prActivity{State: "OPEN", HeadSHA: h, Mergeable: "MERGEABLE"})
	}
	return out
}

func TestWatchActivityChecks(t *testing.T) {
	green := fakeCheck{head: "h1", status: "passed", done: true, checks: []check{mk("build", statePass, 1, false)}}
	failedBuild := mk("build", stateFail, 1, false)
	cases := []struct {
		name   string
		o      options
		since  time.Time
		prs    []prActivity
		checks []fakeCheck
		want   string
	}{
		{"already green: not news", options{}, time.Time{}, heads("h1"), []fakeCheck{green}, "- - - - - -"},
		{"--since does not make old checks news", options{}, time.Unix(1, 0), heads("h1"), []fakeCheck{green}, "- - - - - -"},
		{"--sha wants the verdict it names", options{sha: "h1"}, time.Time{}, heads("h1"), []fakeCheck{green}, "checks passed"},
		{"settle running out is not news", options{}, time.Time{}, heads("h1"),
			[]fakeCheck{{head: "h1", status: "passed", checks: green.checks}, green}, "- - - - - -"},
		{"the workflow run finishing is", options{}, time.Time{}, heads("h1"),
			[]fakeCheck{{head: "h1", checks: []check{mk("build", statePass, 1, true)}}, green}, "- checks passed"},
		{"a re-run on the same commit is", options{}, time.Time{}, heads("h1"),
			[]fakeCheck{green, {head: "h1", checks: []check{mk("build", statePending, 0, true)}},
				{head: "h1", status: "failed", done: true, checks: []check{mk("build", stateFail, 9, false)}}}, "- - checks failed"},
		{"a known failure is not news when a sibling passes", options{}, time.Time{}, heads("h1"),
			[]fakeCheck{{head: "h1", status: "failed", done: true, checks: []check{failedBuild, mk("lint", statePending, 0, false)}},
				{head: "h1", status: "failed", done: true, checks: []check{failedBuild, mk("lint", statePass, 2, false)}}}, "- - - - - -"},
		{"a new head is", options{}, time.Time{}, heads("h1", "h2"),
			[]fakeCheck{green, {head: "h2", status: "passed", done: true, checks: []check{mk("build", statePass, 5, false)}}},
			"- checks passed"},
		{"not while the reads disagree on the head", options{}, time.Time{}, heads("h1"),
			[]fakeCheck{green, {head: "h2", status: "failed", done: true, checks: []check{mk("build", stateFail, 5, false)}}},
			"- - - - - -"},
		{"a head that moved before the baseline has no past", options{}, time.Time{}, heads("h1", "h2"),
			[]fakeCheck{{head: "h2", status: "failed", done: true, checks: []check{mk("build", stateFail, 5, false)}}},
			"- checks failed"},
	}
	for _, c := range cases {
		if got := strings.Join(runActivity(t, c.o, c.since, c.prs, c.checks), " "); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestCheckNews(t *testing.T) {
	// The order GitHub lists checks in does not matter.
	a := observeChecks(result{HeadSHA: "h", Checks: []check{mk("a", statePass, 1, false), mk("b", statePass, 1, false)}})
	b := observeChecks(result{HeadSHA: "h", Checks: []check{mk("b", statePass, 1, false), mk("a", statePass, 1, false)}})
	if kind, _, _ := checkNews(b, map[string]bool{}, a.green, "passed", true); kind != "" {
		t.Errorf("reordered checks: %q", kind)
	}
	// Two attempts that completed in the same second are still two.
	known := map[string]bool{}
	first, second := mk("a", stateFail, 1, false), mk("a", stateFail, 1, false)
	second.attempt = "other"
	_, id1, _ := checkNews(observeChecks(result{HeadSHA: "h", Checks: []check{first}}), known, "", "failed", true)
	_, id2, _ := checkNews(observeChecks(result{HeadSHA: "h", Checks: []check{second}}), known, "", "failed", true)
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Errorf("attempt ids %q, %q", id1, id2)
	}
	// A failure already reported is not news again when fewer remain.
	known = map[string]bool{}
	both := observeChecks(result{HeadSHA: "h", Checks: []check{mk("a", stateFail, 1, false), mk("b", stateFail, 1, false)}})
	one := observeChecks(result{HeadSHA: "h", Checks: []check{mk("a", statePending, 0, false), mk("b", stateFail, 1, false)}})
	checkNews(both, known, "", "failed", true)
	if kind, _, _ := checkNews(one, known, "", "failed", true); kind != "" {
		t.Errorf("shrinking failures: %q", kind)
	}
}

func TestWatchActivityRerunsWhileThrottling(t *testing.T) {
	pass1 := fakeCheck{head: "h1", status: "passed", done: true, checks: []check{mk("build", statePass, 1, false)}}
	fail := fakeCheck{head: "h1", status: "failed", done: true, checks: []check{mk("build", stateFail, 2, false)}}
	pass2 := fakeCheck{head: "h1", status: "passed", done: true, checks: []check{mk("build", statePass, 3, false)}}
	_, res := runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{}, heads("h1"),
		[]fakeCheck{{head: "h1", checks: []check{mk("build", statePending, 0, true)}}, pass1, fail, pass2})
	var kinds []string
	for _, e := range res.Comments {
		kinds = append(kinds, e.Kind)
	}
	if strings.Join(kinds, ",") != "checks passed,checks failed,checks passed" {
		t.Errorf("events: %v", kinds)
	}
	// The failed attempt, for its log, then the checks as they are now.
	if len(res.Checks) != 2 || res.Checks[0].State != stateFail || res.Checks[1].State != statePass {
		t.Errorf("checks: %+v", res.Checks)
	}
}

func TestWatchActivityCheckList(t *testing.T) {
	old := mk("old", stateFail, 1, false)
	// A failure that was there already comes after the new one, for the log budget.
	_, res := runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{}, heads("h1"),
		[]fakeCheck{{head: "h1", status: "failed", done: true, checks: []check{old, mk("new", statePending, 0, false)}},
			{head: "h1", status: "failed", done: true, checks: []check{old, mk("new", stateFail, 2, false)}}})
	if len(res.Checks) != 2 || res.Checks[0].Name != "new" {
		t.Errorf("checks: %+v", res.Checks)
	}
	// A push during the quiet period: the list shows the new head's checks.
	_, res = runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{}, heads("h1", "h1", "h2"),
		[]fakeCheck{{head: "h1", checks: []check{mk("build", statePending, 0, true)}},
			{head: "h1", status: "failed", done: true, checks: []check{mk("build", stateFail, 2, false)}},
			{head: "h2", checks: []check{mk("build", statePending, 0, true)}}})
	if len(res.Checks) != 1 || res.Checks[0].State != statePending {
		t.Errorf("after a push: %+v", res.Checks)
	}
	// A push and a merge before the next poll: no checks of the old head.
	prs := heads("h1", "h1")
	prs = append(prs, prActivity{State: "MERGED", HeadSHA: "h2"})
	_, res = runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{}, prs,
		[]fakeCheck{{head: "h1", checks: []check{mk("build", statePending, 0, true)}},
			{head: "h1", status: "failed", done: true, checks: []check{mk("build", stateFail, 2, false)}}})
	if len(res.Checks) != 0 || res.Summary != nil {
		t.Errorf("merged after a push: %+v", res.Checks)
	}
	// The first failure on the new head keeps its job after a passing re-run.
	_, res = runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{}, heads("h1", "h1", "h2", "h2"),
		[]fakeCheck{{head: "h1", checks: []check{mk("build", statePending, 0, true)}},
			{head: "h1", status: "failed", done: true, checks: []check{mk("build", stateFail, 2, false)}},
			{head: "h2", status: "failed", done: true, checks: []check{mk("build", stateFail, 4, false)}},
			{head: "h2", status: "passed", done: true, checks: []check{mk("build", statePass, 5, false)}}})
	if len(res.Checks) != 2 || res.Checks[0].attempt != "build4" {
		t.Errorf("new head failure: %+v", res.Checks)
	}
}

func TestDedupeTie(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	node := func(id, conclusion string) ctxNode {
		return ctxNode{Typename: "CheckRun", ID: id, Name: "req", Status: "COMPLETED", Conclusion: conclusion,
			StartedAt: &at, CompletedAt: &at}
	}
	// The failed run has the smaller id, so only the failure rule keeps it.
	for _, nodes := range [][]ctxNode{{node("B", "SUCCESS"), node("A", "FAILURE")}, {node("A", "FAILURE"), node("B", "SUCCESS")}} {
		if got := dedupe(nodes); len(got) != 1 || got[0].attempt != "A" {
			t.Errorf("tie: %+v", got)
		}
	}
	// Two failures tied: one row, but both attempts count for --activity.
	got := dedupe([]ctxNode{node("B", "FAILURE"), node("A", "FAILURE")})
	if st := observeChecks(result{HeadSHA: "h", Checks: got}); len(got) != 1 || len(st.failed) != 2 {
		t.Errorf("tied failures: %+v, %v", got, st.failed)
	}
}

func TestTokenEnv(t *testing.T) {
	env := []string{"PATH=/bin", "Gh_Token=a", "github_token=b", "Gh_Enterprise_Token=c", "GH_HOST=ghe.corp"}
	if got := strings.Join(tokenEnv(env, "github.localhost", "ghe.corp"), " "); got != "PATH=/bin GH_HOST=ghe.corp" {
		t.Errorf("other host: %s", got)
	}
	if got := strings.Join(tokenEnv(env, "GHE.corp", "ghe.corp"), " "); got != "PATH=/bin Gh_Enterprise_Token=c GH_HOST=ghe.corp" {
		t.Errorf("GH_HOST: %s", got)
	}
}

func TestWatchActivityState(t *testing.T) {
	pending := []fakeCheck{{head: "h1", checks: []check{mk("build", statePending, 0, false)}}}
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
		append(pending, fakeCheck{err: errors.New("boom")})); strings.Join(got, " ") != "- comment" {
		t.Errorf("checks error: %v", got)
	}
	// While --throttle waits, what was seen is already in the result, for a timeout.
	_, res := runActivityResult(t, options{throttle: durFlag(time.Hour)}, time.Time{},
		[]prActivity{pr("OPEN", "MERGEABLE"), pr("OPEN", "MERGEABLE", comment)}, pending)
	if len(res.Comments) != 1 || res.Status != "timeout" {
		t.Errorf("throttled result: %d events, status %q", len(res.Comments), res.Status)
	}
	// Conflicts: only MERGEABLE -> CONFLICTING, across UNKNOWN.
	for want, seq := range map[string][]string{
		"- - - - - -":        {"UNKNOWN", "CONFLICTING"},
		"- - merge conflict": {"MERGEABLE", "UNKNOWN", "CONFLICTING"},
		"- - - - - - ":       {"CONFLICTING", "UNKNOWN", "CONFLICTING"},
	} {
		var prs []prActivity
		for _, m := range seq {
			prs = append(prs, pr("OPEN", m))
		}
		if got := strings.Join(runActivity(t, options{}, time.Time{}, prs, pending), " "); got != strings.TrimSpace(want) {
			t.Errorf("mergeable %v: %s, want %s", seq, got, want)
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
