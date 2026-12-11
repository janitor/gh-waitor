package main

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	statePass      = "pass"
	stateFail      = "fail"
	statePending   = "pending"
	stateSkipped   = "skipped"
	stateCancelled = "cancelled"
)

type check struct {
	Name        string     `json:"name"`
	Workflow    string     `json:"workflow,omitempty"`
	State       string     `json:"state"`  // pass | fail | pending | skipped | cancelled
	Detail      string     `json:"detail"` // raw GitHub status/conclusion
	URL         string     `json:"url,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// Log is the part of a failed job's log that explains the failure.
	Log     string `json:"log_excerpt,omitempty"`
	LogNote string `json:"log_note,omitempty"`

	key         string
	attempt     string   // GitHub's id of this run or status: tells two attempts apart
	tiedFailed  []string // other failed attempts with the same times, which dedupe folded in
	suiteActive bool     // the workflow run that owns this check has not finished
	suiteID     string
}

func (c check) FullName() string {
	if c.Workflow != "" {
		return c.Workflow + " / " + c.Name
	}
	return c.Name
}

func (c check) failed() bool { return c.State == stateFail || c.State == stateCancelled }

type snapshot struct {
	PRState     string
	HeadSHA     string
	CommittedAt time.Time
	Checks      []check
}

const checksQuery = `
query($owner:String!,$repo:String!,$number:Int!,$cursor:String){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      state
      headRefOid
      commits(last:1){nodes{commit{
        oid
        committedDate
        checkSuites(last:100){nodes{id status workflowRun{workflow{name}}}}
        statusCheckRollup{contexts(first:100,after:$cursor){
          pageInfo{hasNextPage endCursor}
          nodes{
            __typename
            ... on CheckRun{id name status conclusion detailsUrl startedAt completedAt
              checkSuite{id status app{slug} workflowRun{event workflow{name}}}}
            ... on StatusContext{id context state targetUrl createdAt}
          }
        }}
      }}}
    }
  }
}`

type ctxNode struct {
	Typename    string `json:"__typename"`
	ID          string
	Name        string
	Status      string
	Conclusion  string
	DetailsURL  string `json:"detailsUrl"`
	StartedAt   *time.Time
	CompletedAt *time.Time
	CheckSuite  *struct {
		ID          string
		Status      string
		App         *struct{ Slug string }
		WorkflowRun *struct {
			Event    string
			Workflow struct{ Name string }
		}
	}
	Context   string
	State     string
	TargetURL string `json:"targetUrl"`
	CreatedAt *time.Time
}

func (n ctxNode) toCheck() check {
	if n.Typename == "StatusContext" {
		c := check{Name: n.Context, Detail: n.State, URL: n.TargetURL, StartedAt: n.CreatedAt, key: "status|" + n.Context,
			attempt: n.ID}
		switch n.State {
		case "SUCCESS":
			c.State = statePass
		case "PENDING", "EXPECTED":
			c.State = statePending
		default:
			c.State = stateFail
		}
		if c.State != statePending {
			c.CompletedAt = n.CreatedAt
		}
		return c
	}
	c := check{Name: n.Name, URL: n.DetailsURL, StartedAt: n.StartedAt, CompletedAt: n.CompletedAt, attempt: n.ID}
	event, app := "", ""
	if s := n.CheckSuite; s != nil {
		c.suiteActive, c.suiteID = s.Status != "" && s.Status != "COMPLETED", s.ID
		if s.App != nil {
			app = s.App.Slug
		}
		if s.WorkflowRun != nil {
			c.Workflow = s.WorkflowRun.Workflow.Name
			event = s.WorkflowRun.Event
		}
	}
	c.key = "run|" + app + "|" + c.Workflow + "|" + event + "|" + c.Name
	if n.Status != "COMPLETED" {
		c.State, c.Detail, c.CompletedAt = statePending, n.Status, nil
		return c
	}
	c.Detail = n.Conclusion
	switch n.Conclusion {
	case "SUCCESS", "NEUTRAL":
		c.State = statePass
	case "SKIPPED":
		c.State = stateSkipped
	case "CANCELLED":
		c.State = stateCancelled
	default:
		c.State = stateFail
	}
	return c
}

func (c *client) fetchChecks(ctx context.Context, pr prRef) (snapshot, error) {
	var snap snapshot
	var nodes []ctxNode
	var activeRuns map[string][]string // workflow name -> its unfinished runs on this commit
	cursor := any(nil)
	for {
		var resp struct {
			Repository struct {
				PullRequest *struct {
					State      string
					HeadRefOid string
					Commits    struct {
						Nodes []struct {
							Commit struct {
								Oid           string
								CommittedDate time.Time
								CheckSuites   struct {
									Nodes []struct {
										ID, Status  string
										WorkflowRun *struct{ Workflow struct{ Name string } }
									}
								}
								StatusCheckRollup *struct {
									Contexts struct {
										PageInfo struct {
											HasNextPage bool
											EndCursor   string
										}
										Nodes []ctxNode
									}
								}
							}
						}
					}
				}
			}
		}
		vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number, "cursor": cursor}
		if err := c.graphql(ctx, checksQuery, vars, &resp); err != nil {
			return snap, err
		}
		p := resp.Repository.PullRequest
		if p == nil || len(p.Commits.Nodes) == 0 {
			return snap, fatalError{fmt.Sprintf("pull request %s not found or has no commits", pr)}
		}
		commit := p.Commits.Nodes[0].Commit
		if p.HeadRefOid != "" && p.HeadRefOid != commit.Oid {
			// GitHub is still catching up with a push; these checks belong
			// to a commit that is no longer the head.
			return snap, fmt.Errorf("PR head is moving (%s -> %s)", short(commit.Oid), short(p.HeadRefOid))
		}
		if snap.HeadSHA != "" && snap.HeadSHA != commit.Oid {
			// Head moved while paginating: start over on the new commit.
			snap, nodes, cursor = snapshot{}, nil, nil
			continue
		}
		snap.PRState, snap.HeadSHA, snap.CommittedAt = p.State, commit.Oid, commit.CommittedDate
		activeRuns = map[string][]string{}
		for _, cs := range commit.CheckSuites.Nodes {
			if cs.WorkflowRun != nil && cs.Status != "COMPLETED" {
				name := cs.WorkflowRun.Workflow.Name
				activeRuns[name] = append(activeRuns[name], cs.ID)
			}
		}
		if commit.StatusCheckRollup == nil {
			break
		}
		ctxs := commit.StatusCheckRollup.Contexts
		nodes = append(nodes, ctxs.Nodes...)
		if !ctxs.PageInfo.HasNextPage {
			break
		}
		cursor = ctxs.PageInfo.EndCursor
	}
	snap.Checks = reviveSuperseded(dedupe(nodes), activeRuns)
	return snap, nil
}

// dedupe keeps only the latest attempt of each check (re-runs produce several
// entries with the same name) and sorts problems first.
func dedupe(nodes []ctxNode) []check {
	latest := map[string]check{}
	for _, n := range nodes {
		c := n.toCheck()
		if c.Name == "" {
			continue
		}
		if old, ok := latest[c.key]; !ok || supersedes(c, old) {
			latest[c.key] = c
		}
	}
	// A failed attempt tied on its times with the one kept is still an
	// attempt of its own for --activity.
	for _, n := range nodes {
		c := n.toCheck()
		l, ok := latest[c.key]
		if ok && c.failed() && c.attempt != l.attempt && timeOf(c.StartedAt).Equal(timeOf(l.StartedAt)) &&
			timeOf(c.CompletedAt).Equal(timeOf(l.CompletedAt)) {
			l.tiedFailed = append(l.tiedFailed, c.attempt)
			latest[c.key] = l
		}
	}
	out := make([]check, 0, len(latest))
	for _, c := range latest {
		out = append(out, c)
	}
	sortChecks(out)
	return out
}

const supersededDetail = "CANCELLED_SUPERSEDED"

// reviveSuperseded turns a cancelled check back into a pending one when another
// run of the same workflow is queued or in progress on the commit. That is what
// a re-triggered workflow looks like (a draft marked ready, a concurrency group
// replacing a run): the old run's jobs are cancelled, and the new run creates
// its own only as it gets to them. Once the new run has finished, a job that
// never reappeared stays cancelled. activeRuns maps a workflow name to the ids
// of its unfinished check suites.
func reviveSuperseded(checks []check, activeRuns map[string][]string) []check {
	changed := false
	for i, c := range checks {
		if c.State != stateCancelled || c.Workflow == "" {
			continue
		}
		for _, id := range activeRuns[c.Workflow] {
			if id != c.suiteID {
				checks[i].State, checks[i].Detail, checks[i].CompletedAt = statePending, supersededDetail, nil
				changed = true
				break
			}
		}
	}
	if changed {
		sortChecks(checks)
	}
	return checks
}

// sortChecks puts the checks that need attention first.
func sortChecks(checks []check) {
	rank := map[string]int{stateFail: 0, stateCancelled: 1, statePending: 2, statePass: 3, stateSkipped: 4}
	sort.Slice(checks, func(i, j int) bool {
		if rank[checks[i].State] != rank[checks[j].State] {
			return rank[checks[i].State] < rank[checks[j].State]
		}
		return checks[i].FullName() < checks[j].FullName()
	})
}

// supersedes reports whether c is a newer attempt than old. A pending attempt
// always wins: a re-run is only possible once the previous attempt finished,
// and a queued one has no start time to compare yet.
func supersedes(c, old check) bool {
	if (c.State == statePending) != (old.State == statePending) {
		return c.State == statePending
	}
	if cs, os := timeOf(c.StartedAt), timeOf(old.StartedAt); !cs.Equal(os) {
		return cs.After(os)
	}
	if cc, oc := timeOf(c.CompletedAt), timeOf(old.CompletedAt); !cc.Equal(oc) {
		return cc.After(oc)
	}
	// Two runs at the same times: never hide a failure behind a pass, and
	// otherwise pick the same one on every poll.
	if c.failed() != old.failed() {
		return c.failed()
	}
	return c.attempt > old.attempt
}

func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// matchJob reports whether a check matches the job pattern: a case-insensitive
// exact match on the job name or on "workflow / job", with * and ? wildcards.
func matchJob(pattern string, c check) bool {
	expr := regexp.QuoteMeta(strings.ToLower(strings.TrimSpace(pattern)))
	expr = strings.NewReplacer(`\*`, `.*`, `\?`, `.`).Replace(expr)
	re, err := regexp.Compile("^" + expr + "$")
	if err != nil {
		return false
	}
	return re.MatchString(strings.ToLower(c.Name)) || re.MatchString(strings.ToLower(c.FullName()))
}

type evalOpts struct {
	job      string        // empty: all checks
	failFast bool          // finish on the first failure
	settle   time.Duration // all-checks mode: how long "everything complete" must hold
	grace    time.Duration // how long to wait for checks/the job to show up at all
	warmup   time.Duration // minimum age of the head commit before "all done" is believed
}

type verdict struct {
	running bool // nothing visible is pending, but a workflow run is still going
	done    bool
	status  string        // passed | failed | no_checks | job_not_found
	wait    time.Duration // suggested delay before the next poll (0: default interval)
}

// evaluate decides whether waiting is over. headAge is how long the current
// head commit has been observed; it bounds the wait for checks to appear.
// commitAge is how long ago that commit was made or became the head.
func evaluate(all []check, o evalOpts, headAge, commitAge time.Duration, now time.Time) (sel []check, v verdict) {
	sel = all
	if o.job != "" {
		sel = nil
		for _, c := range all {
			if matchJob(o.job, c) {
				sel = append(sel, c)
			}
		}
	}
	if len(sel) == 0 {
		if headAge < o.grace {
			return sel, verdict{wait: min(o.grace-headAge, 5*time.Second)}
		}
		if o.job == "" {
			return sel, verdict{done: true, status: "no_checks"}
		}
		// The job may still be created by a workflow that has not started
		// it yet, so only give up once everything else has settled.
		if rem := unsettled(all, o.settle, now); rem == 0 {
			return sel, verdict{done: true, status: "job_not_found"}
		}
		return sel, verdict{}
	}
	anyFailed, anyPending := false, false
	for _, c := range sel {
		anyFailed = anyFailed || c.failed()
		anyPending = anyPending || c.State == statePending
	}
	status := "passed"
	if anyFailed {
		status = "failed"
	}
	if anyFailed && o.failFast {
		return sel, verdict{done: true, status: status}
	}
	if anyPending {
		return sel, verdict{}
	}
	if o.job == "" {
		// A workflow registers jobs as they become runnable (after their
		// `needs`), so visible checks being complete is not enough: the
		// runs that own them must have finished too.
		for _, c := range sel {
			if c.suiteActive {
				return sel, verdict{running: true}
			}
		}
	}
	if o.job == "" || strings.ContainsAny(o.job, "*?") {
		// Right after a push, a quick check (a bot's status, say) can be
		// done before CI has registered its jobs at all.
		if commitAge < o.warmup {
			return sel, verdict{wait: o.warmup - commitAge}
		}
		// More checks (other workflows, matrix legs) can still show up;
		// require a quiet period since the last completion.
		if rem := unsettled(sel, o.settle, now); rem > 0 {
			return sel, verdict{wait: rem}
		}
	}
	return sel, verdict{done: true, status: status}
}

// unsettled returns how much longer to wait until all checks are complete and
// have been for the settle period; -1 if some are still pending.
func unsettled(checks []check, settle time.Duration, now time.Time) time.Duration {
	var last time.Time
	for _, c := range checks {
		if c.State == statePending {
			return -1
		}
		if c.CompletedAt != nil && c.CompletedAt.After(last) {
			last = *c.CompletedAt
		}
	}
	if rem := settle - now.Sub(last); rem > 0 {
		return rem
	}
	return 0
}

type counts struct {
	Passed    int `json:"passed"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
	Skipped   int `json:"skipped"`
	Pending   int `json:"pending"`
}

func count(checks []check) counts {
	var n counts
	for _, c := range checks {
		switch c.State {
		case statePass:
			n.Passed++
		case stateFail:
			n.Failed++
		case stateCancelled:
			n.Cancelled++
		case stateSkipped:
			n.Skipped++
		default:
			n.Pending++
		}
	}
	return n
}

func (n counts) String() string {
	parts := []string{fmt.Sprintf("%d passed", n.Passed), fmt.Sprintf("%d failed", n.Failed)}
	if n.Cancelled > 0 {
		parts = append(parts, fmt.Sprintf("%d cancelled", n.Cancelled))
	}
	if n.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", n.Skipped))
	}
	if n.Pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", n.Pending))
	}
	return strings.Join(parts, ", ")
}

var jobURLRe = regexp.MustCompile(`/actions/runs/\d+/job/(\d+)`)

// formatChecks lists the checks that need attention: failed, cancelled and
// pending ones. Passed and skipped checks are only counted, unless all is set.
func formatChecks(pr prRef, checks []check, all bool) string {
	var b strings.Builder
	width, hidden := 0, 0
	shown := checks[:0:0]
	for _, c := range checks {
		if !all && (c.State == statePass || c.State == stateSkipped) {
			hidden++
			continue
		}
		shown = append(shown, c)
	}
	checks = shown
	for _, c := range checks {
		// One very long name must not push every other row's columns out.
		if n := len(c.FullName()); n <= 60 {
			width = max(width, n)
		}
	}
	for _, c := range checks {
		dur := ""
		if c.StartedAt != nil && c.CompletedAt != nil && c.CompletedAt.After(*c.StartedAt) {
			dur = c.CompletedAt.Sub(*c.StartedAt).Round(time.Second).String()
		}
		line := fmt.Sprintf("  %-9s %-*s  %-7s", strings.ToUpper(c.State), width, clean(c.FullName(), false), dur)
		if c.State == stateFail && c.Detail != "FAILURE" {
			line += " (" + c.Detail + ")"
		}
		if c.State == statePending && c.Detail == supersededDetail {
			line += " (cancelled in an older run; a newer run of this workflow has not created it yet)"
		}
		if c.State != statePass && c.State != stateSkipped && c.URL != "" {
			line += " " + c.URL
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
		if m := jobURLRe.FindStringSubmatch(c.URL); m != nil && c.State == stateFail {
			switch {
			case c.Log != "":
				for _, l := range strings.Split(c.Log, "\n") {
					b.WriteString(strings.TrimRight("            | "+l, " ") + "\n")
				}
				fmt.Fprintf(&b, "  %-9s full log: gh run view --job %s --log-failed -R %s (once the whole run has finished)\n", "", m[1], pr.RepoArg())
			case c.LogNote != "":
				fmt.Fprintf(&b, "  %-9s %s\n", "", c.LogNote)
			default:
				fmt.Fprintf(&b, "  %-9s logs: gh run view --job %s --log-failed -R %s\n", "", m[1], pr.RepoArg())
			}
		}
	}
	if hidden > 0 && len(checks) > 0 {
		fmt.Fprintf(&b, "  (%d passed or skipped checks not listed; --all lists them)\n", hidden)
	}
	return b.String()
}
