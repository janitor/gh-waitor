package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// --activity waits for the first thing on a pull request that its author may
// have to act on: a finished check run, a comment, a review, a reply in any
// review thread (resolved ones included), a merge-queue removal, a merge
// conflict, or a change of state. It is what an agent supervising a PR until
// it is merged waits on, in place of polling the PR itself.

const activityQuery = `
query($owner:String!,$repo:String!,$number:Int!,$after:String,$first:Boolean!){
  viewer{login}
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      state mergeable headRefOid
      comments(last:100) @include(if:$first){nodes{id url body createdAt updatedAt author{__typename login}}}
      reviews(last:100) @include(if:$first){nodes{id url body state submittedAt updatedAt author{__typename login} commit{oid}}}
      timelineItems(last:50,itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT,CONVERT_TO_DRAFT_EVENT,READY_FOR_REVIEW_EVENT,CLOSED_EVENT,REOPENED_EVENT]) @include(if:$first){
        nodes{
          __typename
          ... on RemovedFromMergeQueueEvent{id createdAt reason actor{__typename login}}
          ... on ConvertToDraftEvent{id createdAt url actor{__typename login}}
          ... on ReadyForReviewEvent{id createdAt url actor{__typename login}}
          ... on ClosedEvent{id createdAt url actor{__typename login}}
          ... on ReopenedEvent{id createdAt actor{__typename login}}
        }
      }
      reviewThreads(first:100,after:$after){
        pageInfo{hasNextPage endCursor}
        nodes{id isResolved path line originalLine
          comments(last:50){nodes{id databaseId url body createdAt publishedAt updatedAt author{__typename login}}}}
      }
    }
  }
}`

// prActivity is one look at a pull request: its state and everything that
// could be news, before deciding what is new.
type prActivity struct {
	Viewer    string
	State     string // OPEN | CLOSED | MERGED
	Mergeable string // MERGEABLE | CONFLICTING | UNKNOWN
	HeadSHA   string
	Events    []event // comments, reviews, thread comments and timeline events
}

type activityNode struct {
	Typename  string `json:"__typename"`
	ID, URL   string
	Body      string
	State     string
	Reason    string
	CreatedAt time.Time
	UpdatedAt time.Time
	// Reviews only: SubmittedAt is nil for someone's unsubmitted draft.
	SubmittedAt *time.Time
	Author      *authorNode
	Actor       *authorNode
	Commit      *struct{ Oid string }
}

func (c *client) fetchActivity(ctx context.Context, pr prRef) (prActivity, error) {
	var a prActivity
	vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number, "after": nil, "first": true}
	for {
		var resp struct {
			Viewer     struct{ Login string }
			Repository struct {
				PullRequest *struct {
					State, Mergeable, HeadRefOid string
					Comments, Reviews            *struct{ Nodes []activityNode }
					TimelineItems                *struct{ Nodes []activityNode }
					ReviewThreads                struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							ID                 string
							IsResolved         bool
							Path               string
							Line, OriginalLine *int
							Comments           struct {
								Nodes []struct {
									ID, URL, Body        string
									DatabaseID           int64 `json:"databaseId"`
									CreatedAt, UpdatedAt time.Time
									PublishedAt          *time.Time // later than CreatedAt for a comment of a pending review
									Author               *authorNode
								}
							}
						}
					}
				}
			}
		}
		if err := c.graphql(ctx, activityQuery, vars, &resp); err != nil {
			return a, err
		}
		p := resp.Repository.PullRequest
		if p == nil {
			return a, fatalError{fmt.Sprintf("pull request %s not found", pr)}
		}
		if vars["first"] == true {
			a.Viewer, a.State, a.Mergeable, a.HeadSHA = resp.Viewer.Login, p.State, p.Mergeable, p.HeadRefOid
			a.Events = append(a.Events, conversationEvents(p.Comments, p.Reviews, p.TimelineItems)...)
		}
		for _, t := range p.ReviewThreads.Nodes {
			line := 0
			if t.Line != nil {
				line = *t.Line
			} else if t.OriginalLine != nil {
				line = *t.OriginalLine
			}
			for _, n := range t.Comments.Nodes {
				at := n.CreatedAt
				if n.PublishedAt != nil {
					at = *n.PublishedAt
				}
				a.Events = append(a.Events, event{Kind: "thread comment", Author: n.Author.login(), At: at,
					URL: n.URL, Body: n.Body, Path: t.Path, Line: line, ID: n.DatabaseID, Thread: t.ID, Resolved: t.IsResolved,
					isBot: n.Author.isBot(), id: n.ID, activity: later(at, n.UpdatedAt),
					fingerprint: n.ID + "@" + n.UpdatedAt.String()})
			}
		}
		if !p.ReviewThreads.PageInfo.HasNextPage {
			return a, nil
		}
		vars["after"], vars["first"] = p.ReviewThreads.PageInfo.EndCursor, false
	}
}

// timelineKinds names the timeline events --activity reports.
var timelineKinds = map[string]string{
	"RemovedFromMergeQueueEvent": "removed from merge queue",
	"ConvertToDraftEvent":        "converted to draft",
	"ReadyForReviewEvent":        "ready for review",
	"ClosedEvent":                "closed",
	"ReopenedEvent":              "reopened",
}

func conversationEvents(comments, reviews, timeline *struct{ Nodes []activityNode }) []event {
	var out []event
	if comments != nil {
		for _, n := range comments.Nodes {
			out = append(out, event{Kind: "comment", Author: n.Author.login(), At: n.CreatedAt, URL: n.URL, Body: n.Body,
				isBot: n.Author.isBot(), id: n.ID, activity: later(n.CreatedAt, n.UpdatedAt),
				fingerprint: n.ID + "@" + n.UpdatedAt.String()})
		}
	}
	if reviews != nil {
		for _, n := range reviews.Nodes {
			// A reply in a review thread is a review of its own with no body;
			// the thread comment reports it, with its file and thread.
			if n.SubmittedAt == nil || (n.State == "COMMENTED" && strings.TrimSpace(n.Body) == "") {
				continue
			}
			e := event{Kind: "review", Author: n.Author.login(), State: n.State, At: *n.SubmittedAt, URL: n.URL, Body: n.Body,
				isBot: n.Author.isBot(), id: n.ID, activity: later(*n.SubmittedAt, n.UpdatedAt),
				fingerprint: n.ID + "@" + n.UpdatedAt.String()}
			if n.Commit != nil {
				e.Commit = n.Commit.Oid
			}
			out = append(out, e)
		}
	}
	if timeline != nil {
		for _, n := range timeline.Nodes {
			kind, ok := timelineKinds[n.Typename]
			if !ok {
				continue
			}
			e := event{Kind: kind, Author: n.Actor.login(), At: n.CreatedAt, URL: n.URL, isBot: n.Actor.isBot(), id: n.ID,
				activity: n.CreatedAt, fingerprint: n.ID}
			if n.Actor == nil {
				e.Author = "" // GitHub itself, e.g. the merge queue
			}
			if n.Reason != "" {
				e.Body = "reason: " + n.Reason
			}
			out = append(out, e)
		}
	}
	return out
}

// selfActions are events that count even when the account gh-waitor runs as
// caused them: being dropped from the merge queue is news whoever queued it.
var selfActions = map[string]bool{"removed from merge queue": true}

// connection says which list of the query an event comes from. Each list is
// read only as far back as its last 100 (or 50) entries, so on the first poll
// gh-waitor notes the newest time in each: an entry that appears later but is
// older than that has only scrolled into view, for instance after a deletion.
func connection(e event) string {
	switch e.Kind {
	case "comment", "review":
		return e.Kind
	case "thread comment":
		return "thread " + e.Thread // each thread lists its own last 50
	}
	return "timeline"
}

// activityBase is what was already there on the first poll.
type activityBase struct {
	ignore map[string]bool      // event ids
	newest map[string]time.Time // per connection
}

func newActivityBase(a prActivity) activityBase {
	b := activityBase{ignore: map[string]bool{}, newest: map[string]time.Time{}}
	for _, e := range a.Events {
		b.ignore[e.id] = true
		b.newest[connection(e)] = later(b.newest[connection(e)], e.At)
	}
	return b
}

// newActivity picks the events of a that are new: not in base (nil with
// --since) and created after since, leaving out the viewer's own comments and
// actions. A PR that is no longer open is reported by its state, so the close
// that made it so (GitHub records one with a merge too) is left out.
func newActivity(a prActivity, base *activityBase, since time.Time) []event {
	lastClose := "" // the close that made the PR closed or came with its merge
	if a.State != "OPEN" {
		for _, e := range a.Events { // the timeline is in order, even within a second
			switch e.Kind {
			case "closed":
				lastClose = e.id
			case "reopened":
				lastClose = ""
			}
		}
	}
	var out []event
	for _, e := range a.Events {
		if !e.At.After(since) || (lastClose != "" && e.id == lastClose) {
			continue
		}
		// Same-second ties with the newest known entry are told apart by id.
		if base != nil && (base.ignore[e.id] || e.At.Before(base.newest[connection(e)])) {
			continue
		}
		if a.Viewer != "" && sameLogin(e.Author, a.Viewer) && !selfActions[e.Kind] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// checkState is what the checks on one head commit looked like.
type checkState struct {
	head   string
	failed map[string]bool // failed attempts: check key and completion time
	green  string          // set when all are complete and none failed: what they were
}

func observeChecks(r result) checkState {
	st := checkState{head: r.HeadSHA, failed: map[string]bool{}}
	checks := append([]check(nil), r.Checks...)
	sort.Slice(checks, func(i, j int) bool { return checks[i].key < checks[j].key })
	var green strings.Builder
	pending := false
	for _, c := range checks {
		if c.failed() {
			st.failed[attemptKey(c)] = true
		}
		for _, id := range c.tiedFailed {
			tied := c
			tied.attempt = id
			st.failed[attemptKey(tied)] = true
		}
		pending = pending || c.State == statePending
		// A workflow run that has not finished may still add jobs.
		fmt.Fprintf(&green, "%s|%s|%s|%s|%t;", c.key, c.attempt, c.State, timeOf(c.CompletedAt).Format(time.RFC3339Nano),
			c.suiteActive)
	}
	if len(st.failed) == 0 && !pending && len(checks) > 0 {
		st.green = green.String()
	}
	return st
}

func attemptKey(c check) string {
	return c.key + "@" + c.attempt + "@" + timeOf(c.CompletedAt).Format(time.RFC3339Nano)
}

// checkNews compares the checks now with what is already known: known holds
// the failed attempts of the commit as the wait began and those reported
// since, and green the passing verdict already seen ("" if none). News is a
// failed attempt not in known, or a passing verdict that differs from green.
// It adds what it reports to known, and returns the new failed attempts.
func checkNews(now checkState, known map[string]bool, green, status string, done bool) (kind, id string, fresh []string) {
	for a := range now.failed {
		if !known[now.head+"@"+a] {
			fresh = append(fresh, a)
			known[now.head+"@"+a] = true
		}
	}
	sort.Strings(fresh)
	switch {
	case len(fresh) > 0:
		return "checks failed", "checks failed@" + now.head + "@" + strings.Join(fresh, ","), fresh
	case done && status == "passed" && now.green != green:
		return "checks passed", "checks passed@" + now.head + "@" + now.green, nil
	}
	return "", "", nil
}

func activityStep(gh *client, pr prRef, o options, since time.Time, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	co := o
	co.failFast = true
	var cr result
	checks := checkStep(gh, pr, co, &cr, func(string, ...any) {})
	fetch := func(ctx context.Context) (prActivity, error) { return gh.fetchActivity(ctx, pr) }
	return watchActivity(pr, o, since, res, progress, fetch, checks, &cr)
}

// watchActivity is --activity with its two GitHub reads passed in: fetch for
// the PR's activity, and checks, a checkStep writing into cr.
func watchActivity(pr prRef, o options, since time.Time, res *result, progress func(string, ...any),
	fetch func(context.Context) (prActivity, error), checks func(context.Context) (bool, time.Duration, error),
	cr *result) func(context.Context) (bool, time.Duration, error) {
	throttle := time.Duration(o.throttle)
	var base *activityBase
	first := true
	mergeable := "" // the last definite answer: MERGEABLE or CONFLICTING
	// The checks as they were on the PR's head when the wait began; with
	// --sha/--head that commit's verdict is wanted even if it is already there.
	firstHead := ""
	knownFailed := map[string]bool{} // head@attempt
	green := ""                      // the passing verdict last seen
	checksBaseSet := o.sha != ""
	// The newly failed jobs reported on shownHead, kept for their logs.
	var failedShown []check
	shownHead := ""
	checksNews := false // the batch has a check event, so the list shows the checks
	seen := map[string]event{}
	var lastFP string
	var lastChange time.Time
	progress("waiting for activity on the pull request")
	add := func(e event, now time.Time) {
		if old, ok := seen[e.id]; ok && e.At.IsZero() {
			e.At = old.At
		}
		if e.At.IsZero() { // a state seen now, not a dated event
			e.At = now
		}
		if e.URL == "" {
			e.URL = pr.WebURL()
		}
		seen[e.id] = e // the latest version, should a comment be edited while throttling
	}
	// record puts what has been seen into the result, also for a timeout.
	record := func(status string) {
		events := make([]event, 0, len(seen))
		var kinds []string
		for _, e := range seen {
			events = append(events, e)
		}
		sort.SliceStable(events, func(i, j int) bool {
			if !events[i].At.Equal(events[j].At) {
				return events[i].At.Before(events[j].At)
			}
			return events[i].id < events[j].id
		})
		for _, e := range events {
			kinds = append(kinds, e.Kind)
		}
		res.Comments, res.Status, res.Message = events, status, strings.Join(kinds, ", ")
	}
	return func(ctx context.Context) (bool, time.Duration, error) {
		a, err := fetch(ctx)
		if err != nil {
			return false, 0, err
		}
		now := time.Now()
		if firstHead == "" {
			firstHead = a.HeadSHA
		}
		if shownHead != "" && a.HeadSHA != shownHead {
			// A push: the checks listed so far belong to the old head.
			res.Checks, res.Summary, failedShown, shownHead = nil, nil, nil, ""
		}
		if base == nil && since.IsZero() {
			b := newActivityBase(a)
			base = &b
		}
		for _, e := range newActivity(a, base, since) {
			add(e, now)
		}
		switch a.Mergeable {
		case "CONFLICTING":
			if mergeable == "MERGEABLE" {
				add(event{Kind: "merge conflict", Body: "the branch conflicts with its base", id: "conflict@" + a.HeadSHA,
					fingerprint: "conflict@" + a.HeadSHA}, now)
			}
			mergeable = a.Mergeable
		case "MERGEABLE":
			mergeable = a.Mergeable
		}
		res.HeadSHA, res.PRState = a.HeadSHA, a.State
		if a.State != "OPEN" { // nothing else is coming: no throttle, no checks
			kind := strings.ToLower(a.State) // merged | closed
			add(event{Kind: kind, id: kind, fingerprint: kind}, now)
			record("activity")
			return true, 0, nil
		}
		checksDone, wait, err := checks(ctx)
		if err != nil && len(seen) == 0 {
			return false, 0, err
		}
		// Checks count only when both reads agree on the head they belong to.
		if err == nil && cr.HeadSHA != "" && cr.HeadSHA == a.HeadSHA {
			st := observeChecks(*cr)
			if !checksBaseSet {
				// Only the commit that was the head when the wait began has
				// a past; a newer one's checks are all news.
				if st.head == firstHead {
					for a := range st.failed {
						knownFailed[st.head+"@"+a] = true
					}
					green = st.green
				}
				checksBaseSet = true
			}
			kind, id, fresh := checkNews(st, knownFailed, green, cr.Status, checksDone)
			if kind != "" {
				if st.green != "" {
					green = st.green
				}
				isFresh := map[string]bool{}
				for _, a := range fresh {
					isFresh[a] = true
				}
				for _, c := range cr.Checks {
					if isFresh[attemptKey(c)] {
						failedShown = append(failedShown, c)
					}
				}
				add(event{Kind: kind, Body: cr.Summary.String(), Commit: cr.HeadSHA,
					URL: pr.WebURL() + "/checks", id: id, fingerprint: id}, now)
				checksNews = true
			}
			if checksNews {
				// Once checks are news, the list shows them as they are now on
				// the head, after the failures reported on it, should a
				// re-run have passed since.
				shownHead = cr.HeadSHA
				res.Checks, res.Summary = withFailures(cr.Checks, failedShown), cr.Summary
			}
		}
		if len(seen) == 0 {
			first = false
			return false, wait, nil
		}
		events := make([]event, 0, len(seen))
		for _, e := range seen {
			events = append(events, e)
		}
		sort.SliceStable(events, func(i, j int) bool { return events[i].id < events[j].id })
		if fp := fingerprint(events); fp != lastFP {
			lastFP, lastChange = fp, now
			if first { // events from before the wait (--since): quiet since the last of them
				var last time.Time
				for _, e := range events {
					last = later(last, e.activity)
				}
				if !last.IsZero() && last.Before(now) {
					lastChange = last
				}
			}
			if throttle > 0 {
				progress("%d event(s) so far; waiting for %s of quiet", len(events), throttle)
			}
		}
		first = false
		if rem := throttle - now.Sub(lastChange); rem > 0 {
			record("timeout") // what a timeout reports; replaced when the quiet period ends
			return false, rem, nil
		}
		record("activity")
		return true, 0, nil
	}
}

// withFailures is the failed attempts in failed, each once, then the rest of
// checks. The new failures come first, so they get their logs before any
// failure that was there already.
func withFailures(checks, failed []check) []check {
	var out []check
	have := map[string]bool{}
	for _, c := range append(append([]check(nil), failed...), checks...) {
		if !have[attemptKey(c)] {
			have[attemptKey(c)] = true
			out = append(out, c)
		}
	}
	return out
}
