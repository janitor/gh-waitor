package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// prRef identifies a pull request.
type prRef struct {
	Host, Owner, Repo string
	Number            int
}

func (p prRef) String() string { return fmt.Sprintf("%s/%s#%d", p.Owner, p.Repo, p.Number) }
func (p prRef) NWO() string    { return p.Owner + "/" + p.Repo }
func (p prRef) WebURL() string {
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", p.Host, p.Owner, p.Repo, p.Number)
}
func (p prRef) RepoArg() string {
	if p.Host == "github.com" {
		return p.NWO()
	}
	return p.Host + "/" + p.NWO()
}

var (
	prURLRe   = regexp.MustCompile(`^(?:https?://)?([^/\s]+)/([^/\s]+)/([^/\s]+)/pull/(\d+)(?:[/?#].*)?$`)
	prShortRe = regexp.MustCompile(`^([\w.-]+)/([\w.-]+)#(\d+)$`)
	prNumRe   = regexp.MustCompile(`^#?(\d+)$`)
)

// parsePR accepts a PR URL, owner/repo#N, or a bare number. For a bare number
// the repository comes from repoFlag ([host/]owner/repo) or, when that is
// empty, from resolveRepo (the repository of the current directory).
func parsePR(arg, repoFlag string, resolveRepo func() (string, error)) (prRef, error) {
	if m := prURLRe.FindStringSubmatch(arg); m != nil {
		n, _ := strconv.Atoi(m[4])
		return prRef{Host: strings.TrimPrefix(m[1], "www."), Owner: m[2], Repo: m[3], Number: n}, nil
	}
	if m := prShortRe.FindStringSubmatch(arg); m != nil {
		n, _ := strconv.Atoi(m[3])
		return prRef{Host: "github.com", Owner: m[1], Repo: m[2], Number: n}, nil
	}
	m := prNumRe.FindStringSubmatch(arg)
	if m == nil {
		return prRef{}, fmt.Errorf("cannot parse pull request %q: expected a PR URL, owner/repo#N, or a number", arg)
	}
	n, _ := strconv.Atoi(m[1])
	repo := repoFlag
	if repo == "" {
		var err error
		if repo, err = resolveRepo(); err != nil {
			return prRef{}, fmt.Errorf("PR given as a number but the repository is unknown (pass -R owner/repo or a PR URL): %w", err)
		}
	}
	parts := strings.Split(strings.TrimSpace(repo), "/")
	switch len(parts) {
	case 2:
		return prRef{Host: "github.com", Owner: parts[0], Repo: parts[1], Number: n}, nil
	case 3:
		return prRef{Host: parts[0], Owner: parts[1], Repo: parts[2], Number: n}, nil
	}
	return prRef{}, fmt.Errorf("invalid repository %q: expected [host/]owner/repo", repo)
}

func repoFromCwd(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "repo", "view", "--json", "url", "-q", ".url").Output()
	if err != nil {
		return "", errors.New("`gh repo view` failed in the current directory")
	}
	u := strings.TrimSpace(string(out))
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	return u, nil
}

// findToken never hands a credential to a host the user has not logged in to:
// the catch-all enterprise token variables are only honoured for GH_HOST.
func findToken(ctx context.Context, host string) (string, error) {
	if host == "github.com" {
		for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
			if v := os.Getenv(k); v != "" {
				return v, nil
			}
		}
	}
	cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", host)
	if host != "github.com" {
		cmd.Env = tokenEnv(os.Environ(), host)
	}
	out, err := cmd.Output()
	if tok := strings.TrimSpace(string(out)); err == nil && tok != "" {
		return tok, nil
	}
	return "", fmt.Errorf("no GitHub token for %s: set GH_TOKEN or run `gh auth login`", host)
}

// tokenEnv is the environment for `gh auth token` for a host other than
// github.com. gh would hand out GH_TOKEN for other hosts too (github.localhost,
// *.ghe.com), and the enterprise variables for any host but the one in GH_HOST.
func tokenEnv(environ []string, host string) []string {
	var ghHost string
	for _, kv := range environ {
		if name, v, _ := strings.Cut(kv, "="); strings.EqualFold(name, "GH_HOST") {
			ghHost = v
		}
	}
	env := []string{}
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) { // Windows names are case-insensitive
		case "GH_TOKEN", "GITHUB_TOKEN":
			continue
		case "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			if !strings.EqualFold(ghHost, host) {
				continue
			}
		}
		env = append(env, kv)
	}
	return env
}

// fatalError marks an API failure that retrying will not fix.
type fatalError struct{ msg string }

func (e fatalError) Error() string { return e.msg }

// rateLimitError says GitHub asked us to come back after wait.
type rateLimitError struct{ wait time.Duration }

func (e rateLimitError) Error() string {
	return fmt.Sprintf("GitHub API rate limit reached; retrying in %s", e.wait.Round(time.Second))
}

// rateLimitWait reads how long GitHub wants us to back off, if it said so.
func rateLimitWait(h http.Header, now time.Time) (time.Duration, bool) {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 {
		return time.Duration(s+1) * time.Second, true
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if ts, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Unix(ts, 0).Sub(now), 0) + time.Second, true
		}
	}
	return 0, false
}

type client struct {
	endpoint, token string
	rest            string // REST API base, no trailing slash
	http            *http.Client
}

func newClient(host, token string) *client {
	endpoint, rest := "https://"+host+"/api/graphql", "https://"+host+"/api/v3" // GitHub Enterprise Server
	if host == "github.com" || strings.HasSuffix(host, ".ghe.com") {
		endpoint, rest = "https://api."+host+"/graphql", "https://api."+host
	}
	return &client{endpoint: endpoint, rest: rest, token: token, http: &http.Client{
		Timeout: 30 * time.Second,
		// The API does not redirect; never follow one with a token attached.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *client) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gh-waitor")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxBody = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBody {
		return fatalError{"GitHub API: response is larger than 64 MiB"}
	}
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("GitHub API: HTTP %d: %s", resp.StatusCode, snippet(raw))
		if wait, ok := rateLimitWait(resp.Header, time.Now()); ok && (resp.StatusCode == 403 || resp.StatusCode == 429) {
			return rateLimitError{wait}
		}
		if resp.StatusCode >= 500 || resp.StatusCode == 429 {
			return errors.New(msg)
		}
		return fatalError{msg}
	}
	var env struct {
		Data   json.RawMessage
		Errors []struct{ Type, Message string }
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("GitHub API: bad response: %w", err)
	}
	if len(env.Errors) > 0 {
		// Never judge from partial data: a field nulled by an error would
		// look like "no checks" or "no comments".
		e := env.Errors[0]
		msg := "GitHub API: " + e.Message
		switch e.Type {
		case "RATE_LIMITED":
			if wait, ok := rateLimitWait(resp.Header, time.Now()); ok {
				return rateLimitError{wait}
			}
			return rateLimitError{time.Minute}
		case "":
			return errors.New(msg) // usually a transient server-side failure
		}
		return fatalError{msg}
	}
	return json.Unmarshal(env.Data, out)
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
