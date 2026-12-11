# gh-waitor

Blocks until something happens on a GitHub pull request, then prints the result.
Made for coding agents: instead of sleeping on a timer and re-checking, the agent
runs one command and reads its output when it returns.

```sh
gh-waitor <pr>                                        # all checks finished
gh-waitor <pr> <job-name>                             # one job finished
gh-waitor <pr> --comment-from=<user>                  # a comment/review from <user>
gh-waitor <pr> --comment-from=<user> --throttle=60    # ...and <user> quiet for 60s
gh-waitor <pr> --review                               # approved or changes requested
gh-waitor <pr> --approvals=2                          # two reviewers approved
gh-waitor <pr> --approve-from=alice,bob               # alice and bob both approved
gh-waitor <pr> --approvals=2 --approve-from=a,b,c,d   # any two of these four approved
gh-waitor <pr> --approvals=3 --approve-from=a,b       # a and b, plus one more reviewer
gh-waitor <pr> --merged                               # the PR is merged
gh-waitor <pr> --ready                                # checks passed and PR approved
gh-waitor <pr> --threads --throttle=60                # new comment in an unresolved review thread
gh-waitor <pr> --activity --throttle=60               # anything the PR's author may have to act on
```

`<pr>` is a PR URL, `owner/repo#123`, or a bare number (repo from `-R` or the
current directory). Run `gh-waitor --help` for every flag.

## Install

```sh
./install.sh            # builds and installs to ~/.local/bin/gh-waitor
```

The script needs Go. It installs to `$PREFIX/bin` (default `~/.local`) and tells you if that directory is not
on your `PATH`. `./install.sh --uninstall` removes it. `gh-waitor --version`
(or `-V`) prints the version; it is read from `VERSION` at build time, so
`go build` and `go install` report it too.

Auth comes from `GH_TOKEN` / `GITHUB_TOKEN` (github.com only), or from the `gh`
CLI login (any host you are logged in to).
No dependencies beyond the Go standard library.

## Behaviour

**Checks.** Covers GitHub Actions jobs, other check runs, and commit statuses on
the PR's head commit. Only the latest attempt of a re-run job counts. The wait
ends when every check is complete, the workflow runs that own them have finished
(a workflow registers jobs only once their `needs` are done), and nothing has
completed for `--settle` (10s). The settle period is a heuristic for checks that
a separate workflow or external app adds late; raise it if yours start slowly.
A head commit younger than `--warmup` (30s) is never judged finished, because
right after a push a bot's status can be done before CI has registered any job.
If the head commit changes while waiting, it follows the new commit.

A cancelled job is not a failure while another run of the same workflow is
queued or in progress on that commit. That is how a re-triggered workflow looks
(a draft marked ready for review, a concurrency group replacing a run): the old
run's jobs are cancelled and the new run creates its own only as it reaches
them. Such a job is shown as pending until the new run reports it; if the new
run finishes without it, the cancellation counts.

- `--head`: use right after a push. It is short for `--sha $(git rev-parse HEAD)`,
  the commit checked out in the current directory. GitHub takes a moment
  to move the PR head, and without this the finished checks of the previous
  commit can be returned.
- `--fail-fast`: return on the first failed check.
- The text output lists only failed, cancelled and pending checks; passed and
  skipped ones are counted in the first line. `--all` lists every check, and
  `--json` always contains all of them.
- Each failed Actions job is followed by an excerpt of its log: the 60 lines
  leading up to the first error (`--log-lines` changes that) and every later
  error line. It is fetched as soon as the job has finished, even while the
  rest of the workflow run is still going, which `gh run view --log-failed`
  cannot do. At most five jobs are fetched; `--no-logs` turns it off.

**Job.** `<job-name>` matches the job name or `workflow / job`, case-insensitive,
with `*` and `?` wildcards. `'build (*)'` waits for every matrix leg that has
appeared, plus the settle period in case more are still being created. If nothing
matches once all other checks have finished, it exits 3 and lists the names that exist.

**Comments.** Matches conversation comments, submitted reviews, and their inline
comments; the bodies are printed in full. `<user>` can be a comma-separated list,
`*` for anyone. `name` matches a user or a bot with that login; `name[bot]`
matches only the bot. By default only comments that
appear after gh-waitor's first poll count. `--since 10m` (or an RFC3339 time)
reaches back instead, which is what to use when the comment may land before the
command starts. `--throttle` restarts its quiet period on new comments and on
edits to matched ones. In the text output every line of a comment body starts
with `| `, so a commenter's words cannot pass for gh-waitor's own lines.

Comment and review bodies are printed as plain text: HTML tags and comments are
removed, collapsed `<details>` sections are opened, and the bookkeeping blocks
review bots attach ("Analysis chain", "Prompt to fix", "Review info" and the
like) are dropped. Code blocks are left untouched. `--raw` prints the bodies as
GitHub stores them.

**Open review threads.** `--threads` waits for a new comment in a review thread
that is still unresolved; comments in resolved threads and conversation comments
do not count. It matches anyone except the account gh-waitor runs as, so your
own replies do not end the wait. `--thread-from=<user>` counts only that author
(`*` is literally anyone, yourself included). `--throttle` and `--since` work as for `--comment-from`.
Each comment is printed with its file and line, its id (for replying through the
API) and its thread id (for resolving the thread).

**Review decision.** `--review` waits until the PR is approved (exit 0) or has
changes requested (exit 1), and prints the deciding reviews with their comments.
It uses GitHub's own review decision, which knows the branch's rules (required
approvals, code owners, stale-review dismissal). On a branch without a review
rule GitHub has no decision, so the latest verdicts of reviewers with write
access are used: any change request wins, otherwise one approval is enough.
`--review-from=<user>` counts only that reviewer's verdict. A verdict that
already exists is returned at once; each is shown with the commit it was given
on, and marked when that is not the current head. To wait for a re-review after
pushing fixes, pass `--since 0` (only verdicts from now on) or `--since 10m`.
If the PR is closed or merged while undecided, it exits 3.

**Checks and review together.** `--ready` waits until all checks have passed
and the PR is approved (exit 0). It ends at once, with exit 1, on the first
failed check or on a change request, and prints the failed checks or the review
with its inline comments (file, line, comment id, text). A change request that
was given on an older commit is not counted, because after a push the PR is
waiting for a re-review; an approval stands whichever commit it was given on.
It accepts the checks flags (`--sha`, `--head`, a job name) and `--review-from` / `--since`.

`--ready` also watches the unresolved review threads, because a reviewer can
answer in an existing thread without changing the verdict. A new comment there
from someone else ends the wait with exit 1 (status `thread_comment`);
`--thread-from` narrows whose comments count and `--throttle` waits until they
stop coming. Whatever the outcome, the output ends with the unresolved threads
in which someone else had the last word, new ones marked `NEW`.
`--no-threads` turns both off.

**Approvals.** `--approvals=<n>` waits until n reviewers with write access have
approved, whatever the branch rule says. `--approve-from=<users>` waits until
every listed user has approved. Together they mean:

| `--approvals` vs the list | Waits for |
| --- | --- |
| smaller (`--approvals=2`, ten logins) | any 2 of the listed users |
| equal | all listed users |
| larger (`--approvals=11`, ten logins) | all listed users plus other reviewers with write access, 11 approvals in total |

The wait ends with exit 1 as soon as a reviewer whose approval would count
requests changes. Only each reviewer's latest verdict counts, `--since` works as
for `--review`, and the flags can be added to `--ready` to replace its "PR is
approved" condition.

**Merge.** `--merged` waits until the PR is merged (exit 0) and prints who
merged it, when, into which branch and as which commit. If the PR is closed
without merging it ends with exit 1. While waiting, progress lines show GitHub's
merge state (blocked, behind, clean, ...) and whether auto-merge is on. Merges
can take a long time; the default `--timeout` of 24h covers most, and
`--timeout 0` waits forever.

**Any activity.** `--activity` is for an agent that looks after a PR until it
is merged: one command that returns on the first thing the PR's author may have
to act on, instead of one waiter per kind of event. It ends on:

- checks on the head commit: at the first failure, or once all have passed;
- a conversation comment or a review (a bare reply in a review thread is
  reported as the thread comment, with its file, line and thread);
- a comment in any review thread, resolved ones included, since a reviewer who
  answers in a resolved thread has reopened it;
- removal from the merge queue, with GitHub's reason;
- a merge conflict that was not there on the previous poll;
- the PR converted to draft, marked ready for review, closed and reopened, or
  reopened;
- the PR merged or closed, also when it already was when the wait began.

Comments and actions of the account gh-waitor runs as do not count, so an
agent's own reply does not end its wait; a removal from the merge queue counts
whoever caused it. Events that were there before the wait began are ignored;
`--since` reaches back instead, as far as the last 100 conversation comments,
100 reviews, 50 timeline events and 50 comments per review thread. Checks as they stood when the wait began do
not count either, `--since` or not, unless `--sha` or `--head` names that
commit; a re-run on the same commit does.
A check that runs twice with the same start and completion second keeps one
attempt; if both fail and one was already failed when the wait began, the other
is not reported.
`--throttle` waits until events stop coming, for a reviewer posting a batch.
The output lists every event with its kind; failed checks come with their log
excerpt. It exits 0 when something happened and 124 on `--timeout`, so an agent
can wait in steps (`--timeout 10m`) and look over the whole PR in between.

## Exit codes

| Code | Meaning |
| ---- | ------- |
| 0 | checks passed / comment arrived / approved / merged / ready / activity |
| 1 | checks failed / changes requested / new thread comment (`--ready`) / closed without merging |
| 2 | usage or API error |
| 3 | nothing to wait for: no checks appeared within `--grace`, or the job does not exist |
| 124 | `--timeout` (default 24h) reached; the last seen state is still printed |

The result goes to stdout (`--json` for a machine-readable object); progress
lines go to stderr (`--quiet` to silence).

## Snippet for agent instructions

```markdown
After pushing to a PR, do not sleep or poll. Run:
  gh-waitor <pr-url> --head
It blocks until CI finishes and prints each check's result. Exit 0 = green, 1 = failed;
any other exit code (3 = no checks found, 124 = timed out) means CI is NOT confirmed green.
To wait for a reviewer or bot: gh-waitor <pr-url> --comment-from=<login> --throttle=60
To wait for CI and the review in one command:
  gh-waitor <pr-url> --ready --head
Exit 0 = checks green and PR approved. Exit 1 = a check failed, changes were requested, or
someone replied in an unresolved review thread; the output lists what to act on.
If your command time limit kills gh-waitor, run the same command again: it resumes from the current state.
These can run for minutes or hours (gh-waitor itself gives up only after 24h): start them in
the background, or pass --timeout <dur> to make gh-waitor return sooner with exit 124.
```
