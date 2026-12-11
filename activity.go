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
      state isDraft mergeable headRefOid
      comments(last:100) @include(if:$first){nodes{id url body createdAt updatedAt author{__typename login}}}
      reviews(last:100) @include(if:$first){nodes{id url body state submittedAt updatedAt author{__typename login} commit{oid}}}
      timelineItems(last:50,itemTypes:[REMOVED_FROM_MERGE_QUEUE_EVENT,CONVERT_TO_DRAFT_EVENT,READY_FOR_REVIEW_EVENT,REOPENED_EVENT]) @include(if:$first){
        nodes{
          __typename
          ... on RemovedFromMergeQueueEvent{id createdAt reason actor{__typename login}}
          ... on ConvertToDraftEvent{id createdAt url actor{__typename login}}
          ... on ReadyForReviewEvent{id createdAt url actor{__typename login}}
          ... on ReopenedEvent{id createdAt actor{__typename login}}
        }
      }
      reviewThreads(first:100,after:$after){
        pageInfo{hasNextPage endCursor}
        nodes{id isResolved path line originalLine
          comments(last:50){nodes{id databaseId url body createdAt updatedAt author{__typename login}}}}
      }
    }
  }
}`

// prActivity is one look at a pull request: its state and everything that
// could be news, before deciding what is new.
type prActivity struct {
	Viewer    string
	State     string // OPEN | CLOSED | MERGED
	IsDraft   bool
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
					IsDraft                      bool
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
			a.Viewer, a.State, a.IsDraft, a.Mergeable, a.HeadSHA = resp.Viewer.Login, p.State, p.IsDraft, p.Mergeable, p.HeadRefOid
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
				a.Events = append(a.Events, event{Kind: "thread comment", Author: n.Author.login(), At: n.CreatedAt,
					URL: n.URL, Body: n.Body, Path: t.Path, Line: line, ID: n.DatabaseID, Thread: t.ID, Resolved: t.IsResolved,
					isBot: n.Author.isBot(), id: n.ID, activity: later(n.CreatedAt, n.UpdatedAt),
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
var selfActions = map[string]bool{"removed from merge queue": true, "reopened": true}

// newActivity picks what is new in a: events not in ignore (what was there on
// the first poll) and created after since, leaving out the viewer's own
// comments and actions. It also reports a merge conflict that was not there on
// the previous poll (prevMergeable; empty on the first), and a PR that is no
// longer open, since then nothing else is coming.
func newActivity(a prActivity, prevMergeable string, ignore map[string]bool, since time.Time) []event {
	var out []event
	for _, e := range a.Events {
		if ignore[e.id] || !e.At.After(since) {
			continue
		}
		if a.Viewer != "" && sameLogin(e.Author, a.Viewer) && !selfActions[e.Kind] {
			continue
		}
		out = append(out, e)
	}
	if a.Mergeable == "CONFLICTING" && prevMergeable != "" && prevMergeable != "CONFLICTING" {
		out = append(out, event{Kind: "merge conflict", Body: "the branch conflicts with its base", id: "conflict@" + a.HeadSHA,
			fingerprint: "conflict@" + a.HeadSHA})
	}
	if a.State != "OPEN" {
		kind := strings.ToLower(a.State) // merged | closed
		out = append(out, event{Kind: kind, id: kind, fingerprint: kind})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func activityStep(gh *client, pr prRef, o options, since time.Time, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	co := o
	co.failFast = true
	var cr result
	checks := checkStep(gh, pr, co, &cr, func(string, ...any) {})
	throttle := time.Duration(o.throttle)
	var ignore map[string]bool
	prevMergeable := ""
	ignoredHead := "" // checks already finished on this head before gh-waitor started
	seen := map[string]event{}
	var lastFP string
	var lastChange time.Time
	progress("waiting for activity on the pull request")
	return func(ctx context.Context) (bool, time.Duration, error) {
		a, err := gh.fetchActivity(ctx, pr)
		if err != nil {
			return false, 0, err
		}
		checksDone, checksWait, err := checks(ctx)
		if err != nil {
			return false, 0, err
		}
		now := time.Now()
		if ignore == nil {
			ignore = map[string]bool{}
			if since.IsZero() {
				for _, e := range a.Events {
					ignore[e.id] = true
				}
				if checksDone && o.sha == "" {
					ignoredHead = cr.HeadSHA
				}
			}
		}
		for _, e := range newActivity(a, prevMergeable, ignore, since) {
			if _, ok := seen[e.id]; ok {
				continue
			}
			if e.At.IsZero() { // a state seen now, not a dated event
				e.At = now
			}
			if e.URL == "" {
				e.URL = pr.WebURL()
			}
			seen[e.id] = e
		}
		prevMergeable = a.Mergeable
		// A verdict on the head commit: failed at the first failure, passed
		// once everything settled. Nothing to wait for is not news.
		if checksDone && cr.HeadSHA != ignoredHead && (cr.Status == "passed" || cr.Status == "failed") {
			id := "checks@" + cr.HeadSHA + "@" + cr.Status
			if _, ok := seen[id]; !ok {
				res.Checks, res.Summary = cr.Checks, cr.Summary // listed only when they are the news
				seen[id] = event{Kind: "checks " + cr.Status, Body: cr.Summary.String(), Commit: cr.HeadSHA, At: now,
					URL: pr.WebURL() + "/checks", id: id, fingerprint: id}
			}
		}
		res.HeadSHA, res.PRState = cr.HeadSHA, a.State
		if res.HeadSHA == "" {
			res.HeadSHA = a.HeadSHA
		}
		events := make([]event, 0, len(seen))
		for _, e := range seen {
			events = append(events, e)
		}
		sort.SliceStable(events, func(i, j int) bool {
			if !events[i].At.Equal(events[j].At) {
				return events[i].At.Before(events[j].At)
			}
			return events[i].id < events[j].id
		})
		res.Comments = events
		if len(events) == 0 {
			return false, checksWait, nil
		}
		if fp := fingerprint(events); fp != lastFP {
			lastFP, lastChange = fp, now
			if throttle > 0 {
				progress("%d event(s) so far; waiting for %s of quiet", len(events), throttle)
			}
		}
		if rem := throttle - now.Sub(lastChange); rem > 0 {
			return false, rem, nil
		}
		var kinds []string
		for _, e := range events {
			kinds = append(kinds, e.Kind)
		}
		res.Status, res.Message = "activity", strings.Join(kinds, ", ")
		return true, 0, nil
	}
}
