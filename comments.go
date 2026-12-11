package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

type inlineComment struct {
	ID   int64  `json:"id,omitempty"` // REST id, for replying or resolving through the API
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
	Body string `json:"body"`
	URL  string `json:"url"`
}

// event is one piece of activity from a watched author: a conversation
// comment or a submitted review together with its inline comments.
type event struct {
	Kind   string          `json:"kind"` // comment | review | thread comment
	Author string          `json:"author"`
	State  string          `json:"state,omitempty"` // reviews: APPROVED, CHANGES_REQUESTED, COMMENTED, ...
	At     time.Time       `json:"at"`
	URL    string          `json:"url"`
	Body   string          `json:"body"`
	Inline []inlineComment `json:"inline_comments,omitempty"`

	// Thread comments: where the thread sits, the comment's REST id (for
	// replying) and the thread's node id (for resolving it).
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	ID     int64  `json:"id,omitempty"`
	Thread string `json:"thread_id,omitempty"`
	New    bool   `json:"new,omitempty"` // appeared while gh-waitor was waiting
	// Resolved: the thread was resolved (--activity reports replies there too).
	Resolved bool `json:"resolved,omitempty"`

	// Commit is the commit a review was given on; it may be older than the head.
	Commit string `json:"commit,omitempty"`

	canPush     bool // reviews: the author has write access
	isBot       bool
	id          string
	activity    time.Time // latest creation or edit, including inline comments
	fingerprint string
}

const reviewFields = `id url body state submittedAt updatedAt authorCanPushToRepository
  author{__typename login} commit{oid} comments(first:100){` + inlineFields + `}`

const inlineFields = `pageInfo{hasNextPage endCursor} nodes{id databaseId url body path line originalLine createdAt updatedAt}`

// Both connections are read newest-first, a page at a time, going back only as
// far as needed.
const commentsQuery = `
query($owner:String!,$repo:String!,$number:Int!,$cb:String,$rb:String,$wc:Boolean!,$wr:Boolean!){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      comments(last:100,before:$cb) @include(if:$wc){
        pageInfo{hasPreviousPage startCursor}
        nodes{id url body createdAt updatedAt author{__typename login}}
      }
      reviews(last:100,before:$rb) @include(if:$wr){
        pageInfo{hasPreviousPage startCursor}
        nodes{` + reviewFields + `}
      }
    }
  }
}`

const moreInlineQuery = `
query($id:ID!,$after:String){
  node(id:$id){... on PullRequestReview{comments(first:100,after:$after){` + inlineFields + `}}}
}`

type authorNode struct {
	Typename string `json:"__typename"`
	Login    string
}

func (a *authorNode) login() string {
	if a == nil {
		return "ghost" // deleted account
	}
	return a.Login
}

func (a *authorNode) isBot() bool { return a != nil && a.Typename == "Bot" }

type inlinePage struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []struct {
		ID, URL, Body, Path  string
		DatabaseID           int64 `json:"databaseId"`
		Line, OriginalLine   *int
		CreatedAt, UpdatedAt time.Time
	}
}

type reviewNode struct {
	ID, URL, Body, State      string
	SubmittedAt               *time.Time
	UpdatedAt                 time.Time
	AuthorCanPushToRepository bool
	Author                    *authorNode
	Commit                    *struct{ Oid string }
	Comments                  inlinePage
}

// reviewEvent turns a submitted review into an event, reading all of its
// inline comments however many there are.
func (c *client) reviewEvent(ctx context.Context, n reviewNode) (event, error) {
	e := event{Kind: "review", Author: n.Author.login(), State: n.State, At: *n.SubmittedAt, URL: n.URL, Body: n.Body,
		id: n.ID, activity: later(*n.SubmittedAt, n.UpdatedAt), fingerprint: n.ID + "@" + n.UpdatedAt.String(),
		canPush: n.AuthorCanPushToRepository, isBot: n.Author.isBot()}
	if n.Commit != nil {
		e.Commit = n.Commit.Oid
	}
	page := n.Comments
	for {
		for _, ic := range page.Nodes {
			line := 0
			if ic.Line != nil {
				line = *ic.Line
			} else if ic.OriginalLine != nil {
				line = *ic.OriginalLine
			}
			e.Inline = append(e.Inline, inlineComment{ID: ic.DatabaseID, Path: ic.Path, Line: line, Body: ic.Body, URL: ic.URL})
			e.fingerprint += "+" + ic.ID + "@" + ic.UpdatedAt.String()
			e.activity = later(e.activity, later(ic.CreatedAt, ic.UpdatedAt))
		}
		if !page.PageInfo.HasNextPage {
			return e, nil
		}
		var more struct {
			Node *struct{ Comments inlinePage }
		}
		mv := map[string]any{"id": n.ID, "after": page.PageInfo.EndCursor}
		if err := c.graphql(ctx, moreInlineQuery, mv, &more); err != nil {
			return e, err
		}
		if more.Node == nil {
			return e, nil
		}
		page = more.Node.Comments
	}
}

const decisionQuery = `
query($owner:String!,$repo:String!,$number:Int!){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      state headRefOid reviewDecision
      latestOpinionatedReviews(first:100){nodes{` + reviewFields + `}}
    }
  }
}`

// reviewState is where a pull request stands with its reviewers.
type reviewState struct {
	PRState  string
	HeadSHA  string
	Decision string  // GitHub's own verdict; empty when the branch has no review rule
	Reviews  []event // each reviewer's latest approval or change request, oldest first
}

func (c *client) fetchReviewState(ctx context.Context, pr prRef) (reviewState, error) {
	var resp struct {
		Repository struct {
			PullRequest *struct {
				State, HeadRefOid, ReviewDecision string
				LatestOpinionatedReviews          struct{ Nodes []reviewNode }
			}
		}
	}
	vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number}
	if err := c.graphql(ctx, decisionQuery, vars, &resp); err != nil {
		return reviewState{}, err
	}
	p := resp.Repository.PullRequest
	if p == nil {
		return reviewState{}, fatalError{fmt.Sprintf("pull request %s not found", pr)}
	}
	st := reviewState{PRState: p.State, HeadSHA: p.HeadRefOid, Decision: p.ReviewDecision}
	for _, n := range p.LatestOpinionatedReviews.Nodes {
		if n.SubmittedAt == nil {
			continue
		}
		e, err := c.reviewEvent(ctx, n)
		if err != nil {
			return st, err
		}
		st.Reviews = append(st.Reviews, e)
	}
	sort.SliceStable(st.Reviews, func(i, j int) bool { return st.Reviews[i].At.Before(st.Reviews[j].At) })
	return st, nil
}

// decideApprovals is the verdict for --approvals / --approve-from. from lists
// reviewers by login, need is a number of approvals; either may be unset.
//
//   - need only: any need reviewers with write access.
//   - from only: every listed reviewer.
//   - need smaller than the list: any need of the listed reviewers.
//   - need larger than the list: every listed reviewer, plus other reviewers
//     with write access until there are need approvals in total.
//
// It returns "changes_requested" as soon as a reviewer whose approval would
// count asks for changes. note says where the count stands. since and head
// work as in decide.
func decideApprovals(st reviewState, need int, from []string, since time.Time, head string) (status string, counted []event, note string) {
	if need == 0 {
		need = len(from)
	}
	othersCount := need > len(from) // reviewers outside the list are needed too
	approvals, listedApprovals, changes := 0, 0, false
	approved := map[string]bool{}
	for _, r := range st.Reviews {
		if !r.At.After(since) || staleChangeRequest(r, head) {
			continue
		}
		listed := false
		for _, f := range from {
			if sameLogin(f, r.Author) {
				listed, approved[f] = true, r.State == "APPROVED"
			}
		}
		if !listed && !(othersCount && r.canPush) {
			continue
		}
		counted = append(counted, r)
		if r.State == "APPROVED" {
			approvals++
			if listed {
				listedApprovals++
			}
		}
		changes = changes || r.State == "CHANGES_REQUESTED"
	}
	var missing []string
	for _, f := range from {
		if !approved[f] {
			missing = append(missing, f)
		}
	}
	// With need at or above the list size every listed reviewer is required.
	listDone := len(missing) == 0 || need < len(from)
	note = fmt.Sprintf("%d of %d approvals", approvals, need)
	if len(missing) > 0 && (approvals < need || !listDone) {
		note += "; not approved yet: " + strings.Join(missing, ", ")
	}
	switch {
	case changes:
		return "changes_requested", counted, note
	case approvals >= need && listDone:
		return "approved", counted, note
	}
	return "", counted, note
}

func staleChangeRequest(r event, head string) bool {
	return head != "" && r.State == "CHANGES_REQUESTED" && r.Commit != "" && r.Commit != head
}

// decide returns "approved", "changes_requested", or "" while still undecided.
// With who set, only those reviewers' verdicts count. Otherwise GitHub's review
// decision is used; on a branch without a review rule GitHub has none, and the
// verdicts of reviewers with write access stand in for it. Verdicts given at or
// before since are ignored, for "wait for a re-review after my push". With
// head set, a change request given on an older commit is ignored too: it has
// not been re-reviewed yet. An approval stands whatever commit it was given
// on, since GitHub itself dismisses stale ones where the repository asks for it.
func decide(st reviewState, who *authorMatcher, since time.Time, head string) (status string, counted []event) {
	approved, changes := false, false
	for _, r := range st.Reviews {
		if !r.At.After(since) || staleChangeRequest(r, head) {
			continue
		}
		if who != nil && !who.match(r.Author, r.isBot) {
			continue
		}
		if who == nil && st.Decision == "" && !r.canPush {
			continue
		}
		counted = append(counted, r)
		approved = approved || r.State == "APPROVED"
		changes = changes || r.State == "CHANGES_REQUESTED"
	}
	if who == nil && st.Decision != "" {
		// GitHub knows the rules (required count, code owners, stale
		// dismissal); only ask that a verdict newer than since exists.
		switch {
		case len(counted) == 0:
			return "", counted
		case st.Decision == "APPROVED":
			return "approved", counted
		case st.Decision == "CHANGES_REQUESTED" && changes:
			return "changes_requested", counted
		}
		return "", counted
	}
	switch {
	case changes:
		return "changes_requested", counted
	case approved:
		return "approved", counted
	}
	return "", counted
}

type backPage struct {
	HasPreviousPage bool
	StartCursor     string
}

type authorMatcher struct {
	any   bool
	names map[string]bool // any account type
	bots  map[string]bool // given as name[bot]: bot accounts only
}

// newAuthorMatcher takes a comma-separated list of logins; "*" matches anyone.
// "name" matches a user or a bot with that login; "name[bot]" only the bot.
func newAuthorMatcher(spec string) authorMatcher {
	m := authorMatcher{names: map[string]bool{}, bots: map[string]bool{}}
	for _, s := range strings.Split(spec, ",") {
		n := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "@"))
		bot := strings.TrimSuffix(n, "[bot]")
		switch {
		case n == "":
		case n == "*":
			m.any = true
		case bot != n:
			m.bots[bot] = true
		default:
			m.names[n] = true
		}
	}
	return m
}

// match takes the login as GraphQL reports it: without the "[bot]" suffix.
func (m authorMatcher) match(login string, isBot bool) bool {
	login = strings.ToLower(login)
	return m.any || m.names[login] || (isBot && m.bots[login])
}

func (m authorMatcher) empty() bool { return !m.any && len(m.names)+len(m.bots) == 0 }

// fetchEvents returns activity by matching authors created after since, oldest
// first. It always reads the newest page of comments and reviews; with deep it
// keeps paging back until it reaches since, for the first poll of a --since run.
func (c *client) fetchEvents(ctx context.Context, pr prRef, who authorMatcher, since time.Time, deep bool) ([]event, error) {
	var out []event
	vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number, "wc": true, "wr": true}
	for vars["wc"] == true || vars["wr"] == true {
		var resp struct {
			Repository struct {
				PullRequest *struct {
					Comments *struct {
						PageInfo backPage
						Nodes    []struct {
							ID, URL, Body        string
							CreatedAt, UpdatedAt time.Time
							Author               *authorNode
						}
					}
					Reviews *struct {
						PageInfo backPage
						Nodes    []reviewNode
					}
				}
			}
		}
		if err := c.graphql(ctx, commentsQuery, vars, &resp); err != nil {
			return nil, err
		}
		p := resp.Repository.PullRequest
		if p == nil {
			return nil, fatalError{fmt.Sprintf("pull request %s not found", pr)}
		}
		vars["wc"], vars["wr"] = false, false
		if cs := p.Comments; cs != nil {
			for _, n := range cs.Nodes {
				if !n.CreatedAt.After(since) || !who.match(n.Author.login(), n.Author.isBot()) {
					continue
				}
				out = append(out, event{Kind: "comment", Author: n.Author.login(), At: n.CreatedAt, URL: n.URL, Body: n.Body,
					id: n.ID, activity: later(n.CreatedAt, n.UpdatedAt), fingerprint: n.ID + "@" + n.UpdatedAt.String()})
			}
			// Nodes are oldest-first: go further back only while the whole
			// page is newer than since.
			if deep && cs.PageInfo.HasPreviousPage && len(cs.Nodes) > 0 && cs.Nodes[0].CreatedAt.After(since) {
				vars["wc"], vars["cb"] = true, cs.PageInfo.StartCursor
			}
		}
		if rs := p.Reviews; rs != nil {
			reachedSince := false
			for _, n := range rs.Nodes {
				if n.SubmittedAt == nil { // someone's unsubmitted draft
					continue
				}
				if !n.SubmittedAt.After(since) {
					reachedSince = true
					continue
				}
				if !who.match(n.Author.login(), n.Author.isBot()) {
					continue
				}
				e, err := c.reviewEvent(ctx, n)
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			}
			if deep && rs.PageInfo.HasPreviousPage && !reachedSince {
				vars["wr"], vars["rb"] = true, rs.PageInfo.StartCursor
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

const threadsQuery = `
query($owner:String!,$repo:String!,$number:Int!,$after:String){
  viewer{login}
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      reviewThreads(first:100,after:$after){
        pageInfo{hasNextPage endCursor}
        nodes{id isResolved path line originalLine
          comments(last:50){nodes{id databaseId url body createdAt updatedAt author{__typename login}}}}
      }
    }
  }
}`

// thread is an unresolved review thread with its latest comments, oldest first.
type thread struct {
	Comments []event
}

// fetchThreads reads every unresolved review thread, because a reply can land
// in any of them, and the login of the account gh-waitor runs as.
func (c *client) fetchThreads(ctx context.Context, pr prRef) (viewer string, threads []thread, err error) {
	vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number, "after": nil}
	for {
		var resp struct {
			Viewer     struct{ Login string }
			Repository struct {
				PullRequest *struct {
					ReviewThreads struct {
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
		if err := c.graphql(ctx, threadsQuery, vars, &resp); err != nil {
			return "", nil, err
		}
		p := resp.Repository.PullRequest
		if p == nil {
			return "", nil, fatalError{fmt.Sprintf("pull request %s not found", pr)}
		}
		viewer = resp.Viewer.Login
		for _, t := range p.ReviewThreads.Nodes {
			if t.IsResolved {
				continue
			}
			line := 0
			if t.Line != nil {
				line = *t.Line
			} else if t.OriginalLine != nil {
				line = *t.OriginalLine
			}
			var th thread
			for _, n := range t.Comments.Nodes {
				th.Comments = append(th.Comments, event{Kind: "thread comment", Author: n.Author.login(), At: n.CreatedAt,
					URL: n.URL, Body: n.Body, Path: t.Path, Line: line, ID: n.DatabaseID, Thread: t.ID, isBot: n.Author.isBot(),
					id: n.ID, activity: later(n.CreatedAt, n.UpdatedAt), fingerprint: n.ID + "@" + n.UpdatedAt.String()})
			}
			threads = append(threads, th)
		}
		if !p.ReviewThreads.PageInfo.HasNextPage {
			return viewer, threads, nil
		}
		vars["after"] = p.ReviewThreads.PageInfo.EndCursor
	}
}

func sameLogin(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "[bot]"), strings.TrimSuffix(b, "[bot]"))
}

// threadEvents picks the thread comments by matching authors created after
// since, oldest first. Comments by exclude (the caller's own login) are left out.
func threadEvents(threads []thread, who authorMatcher, since time.Time, exclude string) []event {
	var out []event
	for _, t := range threads {
		for _, e := range t.Comments {
			if !e.At.After(since) || !who.match(e.Author, e.isBot) || (exclude != "" && sameLogin(e.Author, exclude)) {
				continue
			}
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// awaitingReply returns the last comment of each unresolved thread in which
// someone other than viewer had the last word.
func awaitingReply(threads []thread, viewer string) []event {
	var out []event
	for _, t := range threads {
		if n := len(t.Comments); n > 0 && !sameLogin(t.Comments[n-1].Author, viewer) {
			out = append(out, t.Comments[n-1])
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func fingerprint(events []event) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString(e.fingerprint + ";")
	}
	return b.String()
}

// clean makes text that came from GitHub safe to print: control characters
// (terminal escapes among them) are dropped, and single-line fields lose
// their line breaks.
func clean(s string, multiline bool) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' && multiline, r == '\t':
			return r
		case r == '\n', r == '\r' && !multiline:
			return ' '
		case r < 0x20, r == 0x7f, r >= 0x80 && r < 0xa0, r == ' ', r == ' ':
			return -1
		}
		return r
	}, s)
}

// quote prefixes every line of a body, so text written by a commenter cannot
// be mistaken for gh-waitor's own output.
func quote(b *strings.Builder, indent, body string) {
	body = strings.TrimSpace(clean(body, true))
	if body == "" {
		return
	}
	for _, l := range strings.Split(body, "\n") {
		b.WriteString(strings.TrimRight(indent+"| "+l, " ") + "\n")
	}
}

// formatEvents renders comments for the text output. Lines starting with "|"
// are the commenter's words; everything else is written by gh-waitor.
func formatEvents(events []event) string {
	var b strings.Builder
	for _, e := range events {
		head := e.Kind
		if e.Author != "" {
			head += " by " + clean(e.Author, false)
		}
		if e.State != "" {
			head += " · " + e.State
		}
		if e.Commit != "" {
			head += " · on " + short(e.Commit)
		}
		if e.New {
			head += " · NEW"
		}
		if e.Path != "" {
			head += " · " + clean(e.Path, false)
			if e.Line > 0 {
				head += fmt.Sprintf(":%d", e.Line)
			}
		}
		if e.ID != 0 {
			head += fmt.Sprintf(" · id %d", e.ID)
		}
		if e.Thread != "" {
			head += " · thread " + e.Thread
			if e.Resolved {
				head += " (resolved)"
			}
		}
		fmt.Fprintf(&b, "--- %s · %s · %s\n", head, e.At.UTC().Format(time.RFC3339), e.URL)
		quote(&b, "", e.Body)
		for _, ic := range e.Inline {
			loc := clean(ic.Path, false)
			if ic.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, ic.Line)
			}
			if ic.ID != 0 {
				loc += fmt.Sprintf(" · id %d", ic.ID)
			}
			fmt.Fprintf(&b, "  >> %s · %s\n", loc, ic.URL)
			quote(&b, "  ", ic.Body)
		}
		b.WriteString("\n")
	}
	return b.String()
}
