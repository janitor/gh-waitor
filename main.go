package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `gh-waitor: block until something happens on a GitHub pull request, then print the result.

Usage:
  gh-waitor <pr>                          wait for all checks (pipelines) to finish
  gh-waitor <pr> <job-name>               wait for one job/check to finish
  gh-waitor <pr> --comment-from=<user>    wait for a comment or review from <user>
  gh-waitor <pr> --comment-from=<user> --throttle=<n>
                                          ...and then until <user> has been quiet for n seconds
  gh-waitor <pr> --review                 wait for the review decision: approved or changes requested
  gh-waitor <pr> --review-from=<user>     wait for <user>'s approval or change request
  gh-waitor <pr> --approvals=<n>          wait until n reviewers have approved
  gh-waitor <pr> --approve-from=<users>   wait until every listed user has approved
  gh-waitor <pr> --approvals=<n> --approve-from=<users>
                                          any n of the listed users; or, when n is larger than
                                          the list, all of them plus others up to n approvals
  gh-waitor <pr> --merged                 wait until the PR is merged
  gh-waitor <pr> --ready                  wait for checks and the review decision together
  gh-waitor <pr> --threads                wait for a new comment in an unresolved review thread
  gh-waitor <pr> --activity               wait for anything the PR's author may have to act on

<pr> is a PR URL, owner/repo#123, or a bare number (repo taken from -R or the current directory).
<job-name> matches the job name or "workflow / job", case-insensitive; * and ? are wildcards.
<user> may be a comma-separated list; "*" means anyone.
Durations are seconds (90) or Go durations (90s, 15m, 1h).

Flags:
  -R, --repo [host/]owner/repo  repository, when <pr> is a bare number
  --timeout <dur>      give up after this long (default 24h; 0 = never)
  --interval <dur>     polling interval (default 10s)
  --json               print the result as JSON instead of text
  --no-logs            do not print the log excerpt of failed jobs. By default each failed Actions job
                       is followed by the lines leading up to its error, fetched even while the rest
                       of the workflow run is still going
  --log-lines <n>      how many lines of log to show before the first error (default 60)
  --all                list every check; by default passed and skipped ones are only counted
  --raw                print comment bodies as GitHub stores them; by default HTML is stripped,
                       collapsed sections are opened and review-bot bookkeeping blocks are dropped
  --quiet              no progress lines on stderr
  -V, --version        print the version and exit

 checks:
  --head               same as --sha with the commit checked out in the current directory
                       (git rev-parse HEAD); the short form for "wait for what I just pushed"
  --sha <sha>          wait until the PR head is this commit (prefix ok) before judging checks;
                       use it right after a push so a stale result of the previous commit is not returned
  --fail-fast          return as soon as any check fails instead of waiting for the rest
  --settle <dur>       all checks must have been complete for this long (default 10s)
  --warmup <dur>       do not believe "all done" until the head commit is this old (default 30s),
                       so checks that finish before CI has even registered are not taken as the result
  --grace <dur>        how long to wait for checks to appear at all (default 90s)

 comments:
  --comment-from <user>  wait for a conversation comment, review, or review comment by <user>;
                         name[bot] matches only the bot account, plain name matches either kind
  --throttle <dur>       after the first match, wait until no new/edited matching comments for this long
  --since <dur|time>     also count comments from this far back (10m) or since an RFC3339 time;
                         default: only comments posted after gh-waitor started

 open review threads:
  --threads              wait for a new comment in a review thread that is still unresolved,
                         from anyone but the account gh-waitor runs as
  --thread-from <user>   the same, counting only comments by <user> (same syntax as --comment-from;
                         * is literally anyone, yourself included)
  --throttle <dur>       after the first match, wait until no new/edited matching comments for this long
  --since <dur|time>     also count thread comments from this far back

 review decision:
  --review               wait until the PR is approved or has changes requested. Uses GitHub's own
                         review decision; on a branch without a review rule, the latest verdicts of
                         reviewers with write access. A verdict that already exists counts
  --review-from <user>   only <user>'s verdict counts (same <user> syntax as --comment-from)
  --approvals <n>        wait until n reviewers with write access have approved
  --approve-from <users> wait until every user in the comma-separated list has approved.
                         With --approvals <n> smaller than the list: any n of the listed users.
                         With <n> larger than the list: all of them plus other reviewers with
                         write access, n approvals in total. Ends with exit 1 as soon as a
                         reviewer whose approval would count requests changes. Works with --ready
  --since <dur|time>     ignore verdicts given before this, to wait for a re-review after a push

 checks and review together:
  --ready                wait until all checks have passed and the PR is approved (exit 0). Ends at once
                         on the first failed check or on a change request (exit 1), printing the failed
                         checks or the review comments. A change request given on an older commit is
                         not counted: the PR is waiting for a re-review. Also ends (exit 1) when
                         someone else comments in an unresolved review thread; --thread-from narrows
                         whose comments, --throttle waits for them to stop coming. On exit it lists
                         the unresolved threads where someone else had the last word.
                         --no-threads turns the thread watching and that list off. Takes the
                         checks flags (--sha, --head, a job name) and --review-from / --since

 merge:
  --merged               wait until the PR is merged; ends early if it is closed without merging

 any activity:
  --activity             wait for the first of: checks on the head commit passed or failed (at the
                         first failure), a conversation comment, a review, a comment in any review
                         thread (resolved ones too), removal from the merge queue, a new merge
                         conflict, the PR converted to draft, marked ready or reopened, and the PR
                         merged or closed (also when it already is). Your own comments and actions
                         do not count, except a removal from the merge queue. Checks that had already
                         finished on the head when gh-waitor started do not count either, unless
                         --sha/--head names that commit. Lists every event; exit 0. Takes --sha,
                         --head, --since and --throttle (wait until events stop coming)

Exit codes:
  0    checks passed / comment arrived / approved / merged / ready / activity
  1    checks failed / changes requested / closed without merging
  2    usage or API error
  3    nothing to wait for (no checks appeared, the job does not exist, or the PR was
       closed or merged while waiting for a review)
  124  timed out (the current state is still printed)

Auth: GH_TOKEN / GITHUB_TOKEN, or the gh CLI login.
`

// version is the release number, read from the VERSION file at build time so
// that every way of building (install.sh, go build, go install) reports it.
//
//go:embed VERSION
var versionFile string

const (
	exitOK       = 0
	exitFailed   = 1
	exitError    = 2
	exitNotFound = 3
	exitTimeout  = 124
)

type durFlag time.Duration

func (d *durFlag) String() string { return time.Duration(*d).String() }
func (d *durFlag) Set(s string) error {
	v, err := parseDur(s)
	*d = durFlag(v)
	return err
}

func parseDur(s string) (time.Duration, error) {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		if !(n >= 0 && n <= 1e9) || (n > 0 && n < 1e-3) { // also rejects NaN and Inf
			return 0, errors.New("duration out of range")
		}
		return time.Duration(n * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	if err == nil && d < 0 {
		err = errors.New("negative duration")
	}
	return d, err
}

type options struct {
	logLines                                                                               int
	noLogs                                                                                 bool
	approvals                                                                              int      // --approvals
	approvers                                                                              []string // --approve-from, normalised
	approveFrom                                                                            string
	repo, commentFrom, threadFrom, reviewFrom, since, sha, job                             string
	timeout, interval, settle, grace, warmup, throttle                                     durFlag
	review, merged, ready, threads, notSelf, noThreads, all, raw, failFast, jsonOut, quiet bool
	activity                                                                               bool
}

type result struct {
	PR  string `json:"pr"`
	URL string `json:"url"`
	// passed | failed | no_checks | job_not_found | commented | approved |
	// changes_requested | thread_comment | ready | merged | closed | activity | timeout
	Status         string  `json:"status"`
	ReviewDecision string  `json:"review_decision,omitempty"` // GitHub's own verdict, when the branch has a review rule
	MergeCommit    string  `json:"merge_commit,omitempty"`
	Message        string  `json:"message,omitempty"`
	Waited         float64 `json:"waited_seconds"`
	HeadSHA        string  `json:"head_sha,omitempty"`
	PRState        string  `json:"pr_state,omitempty"`
	Summary        *counts `json:"summary,omitempty"`
	Checks         []check `json:"checks,omitempty"`
	Comments       []event `json:"comments,omitempty"`
	// Threads: unresolved review threads where someone else had the last word.
	Threads []event `json:"open_threads,omitempty"`
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	o := options{timeout: durFlag(24 * time.Hour), interval: durFlag(10 * time.Second),
		settle: durFlag(10 * time.Second), grace: durFlag(90 * time.Second), warmup: durFlag(30 * time.Second)}
	fs := flag.NewFlagSet("gh-waitor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	fs.StringVar(&o.repo, "R", "", "")
	fs.StringVar(&o.repo, "repo", "", "")
	fs.StringVar(&o.commentFrom, "comment-from", "", "")
	fs.StringVar(&o.since, "since", "", "")
	fs.StringVar(&o.reviewFrom, "review-from", "", "")
	fs.StringVar(&o.threadFrom, "thread-from", "", "")
	fs.BoolVar(&o.threads, "threads", false, "")
	fs.BoolVar(&o.review, "review", false, "")
	fs.IntVar(&o.approvals, "approvals", 0, "")
	fs.StringVar(&o.approveFrom, "approve-from", "", "")
	fs.BoolVar(&o.merged, "merged", false, "")
	fs.BoolVar(&o.activity, "activity", false, "")
	fs.BoolVar(&o.ready, "ready", false, "")
	fs.BoolVar(&o.all, "all", false, "")
	fs.BoolVar(&o.raw, "raw", false, "")
	fs.BoolVar(&o.noLogs, "no-logs", false, "")
	fs.IntVar(&o.logLines, "log-lines", 60, "")
	fs.BoolVar(&o.noThreads, "no-threads", false, "")
	fs.StringVar(&o.sha, "sha", "", "")
	localHead := false
	fs.BoolVar(&localHead, "head", false, "")
	fs.Var(&o.timeout, "timeout", "")
	fs.Var(&o.interval, "interval", "")
	fs.Var(&o.settle, "settle", "")
	fs.Var(&o.grace, "grace", "")
	fs.Var(&o.warmup, "warmup", "")
	fs.Var(&o.throttle, "throttle", "")
	fs.BoolVar(&o.failFast, "fail-fast", false, "")
	fs.BoolVar(&o.jsonOut, "json", false, "")
	fs.BoolVar(&o.quiet, "quiet", false, "")
	showVersion := false
	fs.BoolVar(&showVersion, "V", false, "")
	fs.BoolVar(&showVersion, "version", false, "")

	// The flag package stops at the first positional argument; keep parsing
	// so flags may come before, between, or after the positionals.
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return exitOK
			}
			return exitError
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}

	if showVersion {
		fmt.Println("gh-waitor " + strings.TrimSpace(versionFile))
		return exitOK
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, "gh-waitor: "+format+"\n", a...)
		return exitError
	}
	if len(pos) == 0 {
		fs.Usage()
		return exitError
	}
	if len(pos) > 2 {
		return fail("too many arguments: %q (quote job names that contain spaces)", pos[2:])
	}
	if len(pos) == 2 {
		o.job = pos[1]
	}
	if localHead || strings.EqualFold(o.sha, "HEAD") {
		if localHead && o.sha != "" && !strings.EqualFold(o.sha, "HEAD") {
			return fail("--head and --sha name the commit twice; use one of them")
		}
		out, err := exec.Command("git", "rev-parse", "--verify", "HEAD").Output()
		if o.sha = strings.TrimSpace(string(out)); err != nil || o.sha == "" {
			return fail("--head needs a git checkout with a commit in the current directory; pass --sha <commit> instead")
		}
	}
	commentMode, threadFromSet := false, false
	fs.Visit(func(f *flag.Flag) {
		commentMode = commentMode || f.Name == "comment-from"
		threadFromSet = threadFromSet || f.Name == "thread-from"
	})
	if threadFromSet && newAuthorMatcher(o.threadFrom).empty() {
		return fail("--thread-from needs a login (or * for anyone)")
	}
	// --no-threads outside --ready changes nothing, so it is accepted there.
	if o.noThreads && (o.threads || threadFromSet) {
		return fail("--no-threads cannot be combined with --threads or --thread-from")
	}
	if o.logLines < 0 {
		return fail("--log-lines must be 0 or more")
	}
	threadMode := (o.threads || threadFromSet) && !o.ready
	// Without --thread-from, thread comments from anyone but ourselves count.
	o.threads, o.notSelf = false, !threadFromSet
	if !threadFromSet {
		o.threadFrom = "*"
	}
	if threadMode {
		// Thread mode is comment mode reading a different source.
		if commentMode {
			return fail("--threads and --comment-from cannot be combined; run them as two commands")
		}
		o.threads, commentMode, o.commentFrom = true, true, o.threadFrom
	}
	reviewFromSet := false
	fs.Visit(func(f *flag.Flag) { reviewFromSet = reviewFromSet || f.Name == "review-from" })
	approveFromSet, approvalsSet := false, false
	fs.Visit(func(f *flag.Flag) {
		approveFromSet = approveFromSet || f.Name == "approve-from"
		approvalsSet = approvalsSet || f.Name == "approvals"
	})
	for _, a := range strings.Split(o.approveFrom, ",") {
		if a = strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(a), "@")), "[bot]"); a != "" {
			o.approvers = append(o.approvers, a)
		}
	}
	approvalMode := approvalsSet || approveFromSet
	switch {
	case approvalsSet && o.approvals < 1:
		return fail("--approvals needs a number of 1 or more")
	case approveFromSet && (len(o.approvers) == 0 || strings.Contains(o.approveFrom, "*")):
		return fail("--approve-from needs one or more logins")
	case approvalMode && reviewFromSet:
		return fail("--review-from cannot be combined with --approvals or --approve-from")
	}
	reviewMode := (o.review || reviewFromSet || approvalMode) && !o.ready // review only
	switch {
	case o.activity && (o.ready || o.merged || commentMode || reviewMode || o.job != "" || o.failFast || o.noThreads):
		return fail("--activity already watches checks, comments, reviews, threads and the merge; it takes only --sha, --head, --since and --throttle")
	case o.ready && (o.merged || commentMode || o.review):
		return fail("--ready already waits for checks and the review; it cannot be combined with --review, --merged or --comment-from")
	case o.merged && (reviewMode || commentMode || o.job != ""):
		return fail("--merged cannot be combined with a job name, --comment-from or --review; run them as two commands")
	case o.merged && (o.throttle != 0 || o.since != "" || o.sha != "" || o.failFast):
		return fail("--throttle, --since, --sha and --fail-fast do not apply with --merged")
	case reviewFromSet && newAuthorMatcher(o.reviewFrom).empty():
		return fail("--review-from needs a login (or * for anyone)")
	case reviewMode && (commentMode || o.job != ""):
		return fail("--review cannot be combined with a job name or --comment-from; run them as two commands")
	case reviewMode && (o.throttle != 0 || o.sha != "" || o.failFast):
		return fail("--throttle, --sha and --fail-fast do not apply with --review")
	case commentMode && newAuthorMatcher(o.commentFrom).empty():
		return fail("--comment-from / --thread-from needs a login (or * for anyone)")
	case commentMode && o.job != "":
		return fail("a job name and --comment-from / --threads cannot be combined; run them as two commands")
	case !commentMode && !reviewMode && !o.ready && !o.activity && (o.throttle != 0 || o.since != ""):
		return fail("--throttle and --since only apply with --comment-from, --review, --ready or --activity")
	case commentMode && (o.sha != "" || o.failFast):
		return fail("--sha and --fail-fast only apply when waiting for checks")
	case o.interval < durFlag(time.Second):
		return fail("--interval must be at least 1s")
	}

	start := time.Now()
	// Zero: no --since, so "new" means "not there on the first poll". That
	// avoids comparing this machine's clock with GitHub's timestamps.
	var since time.Time
	if o.since != "" {
		if d, err := parseDur(o.since); err == nil {
			since = start.Add(-d)
		} else if t, err := time.Parse(time.RFC3339, o.since); err == nil {
			since = t
		} else {
			return fail("invalid --since %q: expected a duration (10m) or an RFC3339 time", o.since)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(o.timeout))
		defer cancel()
	}

	pr, err := parsePR(pos[0], o.repo, func() (string, error) { return repoFromCwd(ctx) })
	if err != nil {
		return fail("%v", err)
	}
	token, err := findToken(ctx, pr.Host)
	if err != nil {
		return fail("%v", err)
	}
	gh := newClient(pr.Host, token)

	progress := func(format string, a ...any) {
		if !o.quiet {
			fmt.Fprintf(os.Stderr, "[%s] %s\n", time.Since(start).Round(time.Second), fmt.Sprintf(format, a...))
		}
	}

	res := result{PR: pr.String(), URL: pr.WebURL()}
	var step func(context.Context) (bool, time.Duration, error)
	if o.activity {
		step = activityStep(gh, pr, o, since, &res, progress)
	} else if o.merged {
		step = mergeStep(gh, pr, &res, progress)
	} else if o.ready {
		step = readyStep(gh, pr, o, since, &res, progress)
	} else if reviewMode {
		step = reviewStep(gh, pr, o, since, false, &res, progress)
	} else if commentMode {
		step = commentStep(gh, pr, o, since, &res, progress)
	} else {
		step = checkStep(gh, pr, o, &res, progress)
	}
	err = poll(ctx, time.Duration(o.interval), step, progress)
	res.Waited = time.Since(start).Round(time.Second).Seconds()

	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.Status = "timeout"
		last := res.Message
		res.Message = fmt.Sprintf("timed out after %s; state below is the last one seen", time.Duration(o.timeout))
		if last != "" {
			res.Message += "\n" + last
		}
	case ctx.Err() != nil:
		return 130
	default:
		return fail("%v", err)
	}
	if !o.noLogs {
		// Its own deadline: the failure is worth explaining even when the
		// wait itself has just timed out.
		lctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		attachLogs(lctx, gh, pr, res.Checks, o.logLines)
		cancel()
	}
	emit(pr, o, res)
	switch res.Status {
	case "passed", "commented", "approved", "merged", "ready", "activity":
		return exitOK
	case "failed", "changes_requested", "thread_comment":
		return exitFailed
	case "closed":
		if o.merged {
			return exitFailed
		}
	case "timeout":
		return exitTimeout
	}
	return exitNotFound
}

// poll runs step until it reports done. Transient API errors are retried a few
// times with backoff; fatalError and context errors end the wait.
func poll(ctx context.Context, interval time.Duration, step func(context.Context) (bool, time.Duration, error),
	progress func(string, ...any)) error {
	const maxFails = 6
	fails := 0
	for {
		done, next, err := step(ctx)
		if err == nil && done {
			return nil // a verdict reached just as the deadline hit still counts
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var rl rateLimitError
		if errors.As(err, &rl) {
			progress("%v", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(rl.wait):
			}
			continue
		}
		if err != nil {
			var fe fatalError
			if fails++; errors.As(err, &fe) || fails >= maxFails {
				return err
			}
			next = min(time.Duration(fails)*interval, time.Minute)
			progress("warning: %v (retry %d/%d in %s)", err, fails, maxFails-1, next)
		} else {
			fails = 0
			if done {
				return nil
			}
		}
		if next <= 0 || (err == nil && next > interval) {
			next = interval
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(next):
		}
	}
}

func checkStep(gh *client, pr prRef, o options, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	eo := evalOpts{job: o.job, failFast: o.failFast, settle: time.Duration(o.settle), grace: time.Duration(o.grace),
		warmup: time.Duration(o.warmup)}
	var freshAt time.Time // when the current head commit was made, or when we saw it become the head
	wantSHA := strings.ToLower(o.sha)
	var head, lastLine string
	hadChecks := false // checks were seen on the current head
	var headSeen time.Time
	say := func(format string, a ...any) {
		if line := fmt.Sprintf(format, a...); line != lastLine {
			lastLine = line
			progress("%s", line)
		}
	}
	return func(ctx context.Context) (bool, time.Duration, error) {
		snap, err := gh.fetchChecks(ctx, pr)
		if err != nil {
			return false, 0, err
		}
		now := time.Now()
		if snap.HeadSHA != head {
			if head != "" {
				progress("PR head changed %s -> %s; waiting on the new commit", short(head), short(snap.HeadSHA))
			}
			freshAt = snap.CommittedAt
			if head != "" || freshAt.After(now) {
				freshAt = now
			}
			head, headSeen, hadChecks = snap.HeadSHA, now, false
		}
		if len(snap.Checks) == 0 && hadChecks {
			return false, 0, errors.New("GitHub returned no checks for a commit that had some; retrying")
		}
		hadChecks = hadChecks || len(snap.Checks) > 0
		res.HeadSHA, res.PRState = snap.HeadSHA, snap.PRState
		if wantSHA != "" && !strings.HasPrefix(snap.HeadSHA, wantSHA) {
			res.Checks, res.Summary = nil, nil
			res.Message = fmt.Sprintf("PR head is %s, still waiting for %s to become the head", short(snap.HeadSHA), o.sha)
			headSeen, freshAt = now, now
			say("waiting for commit %s to become the PR head (currently %s)", o.sha, short(snap.HeadSHA))
			return false, 0, nil
		}
		res.Message = ""
		sel, v := evaluate(snap.Checks, eo, now.Sub(headSeen), now.Sub(freshAt), now)
		n := count(sel)
		res.Checks, res.Summary = sel, &n
		if v.done {
			res.Status = v.status
			switch v.status {
			case "no_checks":
				res.Message = fmt.Sprintf("no checks appeared on %s within %s", short(snap.HeadSHA), time.Duration(o.grace))
			case "job_not_found":
				var names []string
				for _, c := range snap.Checks {
					names = append(names, clean(c.FullName(), false))
				}
				res.Message = fmt.Sprintf("no check matches %q on %s", o.job, short(snap.HeadSHA))
				if len(names) > 0 {
					res.Message += "; available: " + strings.Join(names, ", ")
				}
				res.Summary = nil
			}
			return true, 0, nil
		}
		switch {
		case len(sel) == 0 && o.job != "":
			say("%s: waiting for a check matching %q to appear", short(head), o.job)
		case len(sel) == 0:
			say("%s: waiting for checks to appear", short(head))
		default:
			var running []string
			for _, c := range sel {
				if c.State == statePending {
					running = append(running, clean(c.FullName(), false))
				}
			}
			line := fmt.Sprintf("%s: %d/%d done, %d failed", short(head), len(sel)-n.Pending, len(sel), n.Failed+n.Cancelled)
			if len(running) > 4 {
				running = append(running[:4], fmt.Sprintf("+%d more", len(running)-4))
			}
			if len(running) > 0 {
				line += "; pending: " + strings.Join(running, ", ")
			}
			if v.running {
				line += "; a workflow run is still in progress and may add jobs"
			}
			say("%s", line)
		}
		return false, v.wait, nil
	}
}

func commentStep(gh *client, pr prRef, o options, since time.Time, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	who := newAuthorMatcher(o.commentFrom)
	what := "comment"
	if o.threads {
		what = "comment in an unresolved review thread"
	}
	from := threadAuthors(o)
	throttle := time.Duration(o.throttle)
	var lastFP string
	var lastChange time.Time
	var ignore map[string]bool // without --since: what was already there on the first poll
	seen := map[string]event{} // matches so far; kept even if they scroll out of the fetched window
	first := true
	if !o.ready {
		progress("waiting for a %s from %s", what, from)
	}
	return func(ctx context.Context) (bool, time.Duration, error) {
		var fetched []event
		var err error
		var open []event // unresolved threads where someone else had the last word
		if o.threads {
			var viewer string
			var threads []thread
			if viewer, threads, err = gh.fetchThreads(ctx, pr); err == nil {
				exclude := ""
				if o.notSelf {
					exclude = viewer
				}
				fetched, open = threadEvents(threads, who, since, exclude), awaitingReply(threads, viewer)
			}
		} else {
			fetched, err = gh.fetchEvents(ctx, pr, who, since, first && !since.IsZero())
		}
		if err != nil {
			return false, 0, err
		}
		now := time.Now()
		if since.IsZero() && ignore == nil {
			ignore = map[string]bool{}
			for _, e := range fetched {
				ignore[e.id] = true
			}
		}
		for _, e := range fetched {
			if !ignore[e.id] {
				seen[e.id] = e
			}
		}
		events := make([]event, 0, len(seen))
		for _, e := range seen {
			events = append(events, e)
		}
		sort.Slice(events, func(i, j int) bool {
			if !events[i].At.Equal(events[j].At) {
				return events[i].At.Before(events[j].At)
			}
			return events[i].id < events[j].id
		})
		res.Comments = events
		for i := range open {
			_, open[i].New = seen[open[i].id]
		}
		res.Threads = open
		if fp := fingerprint(events); fp != lastFP {
			lastFP, lastChange = fp, now
			if first {
				// Comments that predate this run (--since): measure the
				// quiet period from the last time one was posted or edited.
				var last time.Time
				for _, e := range events {
					last = later(last, e.activity)
				}
				if !last.IsZero() && last.Before(now) {
					lastChange = last
				}
			}
			if len(events) > 0 && throttle > 0 {
				progress("%d comment(s) so far; waiting for %s of quiet", len(events), throttle)
			}
		}
		first = false
		if len(events) == 0 {
			return false, 0, nil
		}
		if rem := throttle - now.Sub(lastChange); rem > 0 {
			return false, rem, nil
		}
		res.Status = "commented"
		return true, 0, nil
	}
}

const mergeQuery = `
query($owner:String!,$repo:String!,$number:Int!){
  repository(owner:$owner,name:$repo){
    pullRequest(number:$number){
      state headRefOid baseRefName mergedAt mergeStateStatus
      mergedBy{login} mergeCommit{oid} autoMergeRequest{enabledAt}
    }
  }
}`

func mergeStep(gh *client, pr prRef, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	lastLine := ""
	return func(ctx context.Context) (bool, time.Duration, error) {
		var resp struct {
			Repository struct {
				PullRequest *struct {
					State, HeadRefOid, BaseRefName, MergeStateStatus string
					MergedAt                                         *time.Time
					MergedBy                                         *authorNode
					MergeCommit                                      *struct{ Oid string }
					AutoMergeRequest                                 *struct{ EnabledAt *time.Time }
				}
			}
		}
		vars := map[string]any{"owner": pr.Owner, "repo": pr.Repo, "number": pr.Number}
		if err := gh.graphql(ctx, mergeQuery, vars, &resp); err != nil {
			return false, 0, err
		}
		p := resp.Repository.PullRequest
		if p == nil {
			return false, 0, fatalError{fmt.Sprintf("pull request %s not found", pr)}
		}
		res.HeadSHA, res.PRState = p.HeadRefOid, p.State
		switch p.State {
		case "MERGED":
			res.Status = "merged"
			res.Message = "merged into " + clean(p.BaseRefName, false)
			if p.MergedBy != nil {
				res.Message += " by " + clean(p.MergedBy.Login, false)
			}
			if p.MergedAt != nil {
				res.Message += " at " + p.MergedAt.UTC().Format(time.RFC3339)
			}
			if p.MergeCommit != nil {
				res.MergeCommit = p.MergeCommit.Oid
				res.Message += " as commit " + short(p.MergeCommit.Oid)
			}
			return true, 0, nil
		case "CLOSED":
			res.Status = "closed"
			res.Message = "the pull request was closed without being merged"
			return true, 0, nil
		}
		line := "waiting for the merge; GitHub merge state: " + strings.ToLower(p.MergeStateStatus)
		if p.AutoMergeRequest != nil {
			line += ", auto-merge is on"
		}
		res.Message = line
		if line != lastLine {
			lastLine = line
			progress("%s", line)
		}
		return false, 0, nil
	}
}

// readyStep waits for checks and the review decision together. It ends as soon
// as either side is bad, and otherwise when both are good.
func readyStep(gh *client, pr prRef, o options, since time.Time, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	o.failFast = true
	var cr, rr, tr result
	checks := checkStep(gh, pr, o, &cr, progress)
	review := reviewStep(gh, pr, o, since, true, &rr, progress)
	to := o
	to.threads, to.commentFrom = true, o.threadFrom
	threads := commentStep(gh, pr, to, since, &tr, progress)
	if o.noThreads {
		threads = func(context.Context) (bool, time.Duration, error) { return false, 0, nil }
	}
	return func(ctx context.Context) (bool, time.Duration, error) {
		checksDone, wait, err := checks(ctx)
		if err != nil {
			return false, 0, err
		}
		reviewDone, _, err := review(ctx)
		if err != nil {
			return false, 0, err
		}
		threadDone, threadWait, err := threads(ctx)
		if err != nil {
			return false, 0, err
		}
		res.HeadSHA, res.PRState, res.Summary, res.Checks = cr.HeadSHA, cr.PRState, cr.Summary, cr.Checks
		res.ReviewDecision, res.Comments, res.Threads = rr.ReviewDecision, rr.Comments, tr.Threads
		switch {
		case checksDone && cr.Status != "passed": // failed, or nothing to wait for
			res.Status, res.Message = cr.Status, cr.Message
		case reviewDone && rr.Status != "approved": // changes requested, or the PR was closed
			res.Status, res.Message = rr.Status, rr.Message
		case threadDone:
			res.Status = "thread_comment"
			res.Message = fmt.Sprintf("%d new comment(s) from %s in unresolved review threads", len(tr.Comments), threadAuthors(to))
		case len(tr.Comments) > 0: // new thread comments, still arriving (--throttle)
			res.Message = "new thread comments are arriving; waiting for them to stop"
			return false, threadWait, nil
		case checksDone && reviewDone:
			res.Status, res.Message = "ready", ""
		default:
			var waiting []string
			if !checksDone {
				waiting = append(waiting, "checks")
			}
			if !reviewDone {
				waiting = append(waiting, "review decision")
			}
			res.Message = "still waiting for: " + strings.Join(waiting, ", ")
			return false, wait, nil
		}
		return true, 0, nil
	}
}

// threadAuthors names whose thread comments are being watched.
func threadAuthors(o options) string {
	if o.threads && o.notSelf {
		return "anyone else"
	}
	return o.commentFrom
}

func reviewStep(gh *client, pr prRef, o options, since time.Time, headOnly bool, res *result, progress func(string, ...any)) func(context.Context) (bool, time.Duration, error) {
	var who *authorMatcher
	if o.reviewFrom != "" {
		m := newAuthorMatcher(o.reviewFrom)
		who = &m
	}
	lastLine := ""
	return func(ctx context.Context) (bool, time.Duration, error) {
		st, err := gh.fetchReviewState(ctx, pr)
		if err != nil {
			return false, 0, err
		}
		head := ""
		if headOnly {
			head = st.HeadSHA
		}
		status, counted := decide(st, who, since, head)
		note := ""
		if o.approvals > 0 || len(o.approvers) > 0 {
			status, counted, note = decideApprovals(st, o.approvals, o.approvers, since, head)
		}
		res.HeadSHA, res.PRState, res.ReviewDecision, res.Comments = st.HeadSHA, st.PRState, st.Decision, counted
		res.Message = note
		if status != "" {
			res.Status = status
			return true, 0, nil
		}
		if st.PRState != "OPEN" {
			res.Status = "closed"
			res.Message = "the pull request is no longer open, so no review decision is coming"
			return true, 0, nil
		}
		line := "waiting for a review decision"
		for _, r := range st.Reviews {
			if staleChangeRequest(r, head) && (who == nil || who.match(r.Author, r.isBot)) {
				line = fmt.Sprintf("%s requested changes on older commit %s; waiting for a re-review of %s",
					clean(r.Author, false), short(r.Commit), short(head))
			}
		}
		switch {
		case who != nil:
			line = "waiting for a verdict from " + o.reviewFrom
		case st.Decision == "REVIEW_REQUIRED" && len(counted) > 0:
			line = fmt.Sprintf("%d verdict(s) so far, but GitHub still requires more review", len(counted))
		}
		if note != "" {
			line = "waiting for approvals: " + note
		}
		res.Message = line
		if line != lastLine {
			lastLine = line
			progress("%s", line)
		}
		return false, 0, nil
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func emit(pr prRef, o options, res result) {
	if !o.raw {
		plainEvents(res.Comments)
		plainEvents(res.Threads)
	}
	if o.jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(res)
		return
	}
	head := fmt.Sprintf("%s: %s", strings.ToUpper(res.Status), res.PR)
	if o.job != "" {
		head += fmt.Sprintf(" job %q", o.job)
	}
	if res.HeadSHA != "" {
		head += " @ " + short(res.HeadSHA)
	}
	if res.Summary != nil {
		head += " — " + res.Summary.String()
	}
	if o.commentFrom != "" {
		what := "comment(s)"
		if o.threads {
			what = "comment(s) in unresolved threads"
		}
		head += fmt.Sprintf(" — %d %s from %s", len(res.Comments), what, threadAuthors(o))
	}
	if o.review || o.ready || o.reviewFrom != "" || o.approvals > 0 || len(o.approvers) > 0 {
		var verdicts []string
		for _, e := range res.Comments {
			v := clean(e.Author, false) + " " + e.State
			if e.Commit != "" && e.Commit != res.HeadSHA {
				v += " (on older commit " + short(e.Commit) + ")"
			}
			verdicts = append(verdicts, v)
		}
		if len(verdicts) > 0 {
			head += " — " + strings.Join(verdicts, ", ")
		}
	}
	head += fmt.Sprintf(" (waited %s)", time.Duration(res.Waited*float64(time.Second)))
	fmt.Println(head)
	if res.PRState != "" && res.PRState != "OPEN" && !o.merged {
		fmt.Printf("note: the pull request is %s\n", res.PRState)
	}
	if res.Message != "" {
		fmt.Println(res.Message)
	}
	if len(res.Checks) > 0 {
		fmt.Print(formatChecks(pr, res.Checks, o.all))
	}
	if len(res.Comments) > 0 {
		fmt.Println()
		fmt.Print(strings.TrimRight(formatEvents(res.Comments), "\n") + "\n")
	}
	if o.ready && len(res.Threads) > 0 {
		fmt.Printf("\nUnresolved review threads where someone else had the last word (%d):\n\n", len(res.Threads))
		fmt.Print(strings.TrimRight(formatEvents(res.Threads), "\n") + "\n")
	}
}
