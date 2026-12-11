package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub speaks to the GitHub API as an App. It knows just enough to create,
// count and delete runners, and to look at the jobs they ran. Target is an
// organization, or owner/repo for a personal account.
type GitHub struct {
	API       string
	Target    string
	AppID     string
	InstallID string
	GroupID   int
	Key       *rsa.PrivateKey
	HTTP      *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	checked time.Time // when warnOld last looked
	limit   limit
}

func (g *GitHub) runnersPath() string {
	if strings.Contains(g.Target, "/") {
		return "/repos/" + g.Target + "/actions/runners"
	}
	return "/orgs/" + g.Target + "/actions/runners"
}

// mark begins the name of every runner on GitHub. GitHub shows who ran a job by
// the runner's name, and this is how the Testpilot badge knows it was us.
const mark = "testpilot-"

// Start registers a runner that is good for one job.
func (g *GitHub) Start(ctx context.Context, name string, labels []string) (runner, error) {
	body := map[string]any{"name": mark + name, "runner_group_id": g.GroupID, "labels": labels, "work_folder": "_work"}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		JIT string `json:"encoded_jit_config"`
	}
	if _, err := g.call(ctx, "POST", g.runnersPath()+"/generate-jitconfig", body, &out); err != nil {
		return runner{}, err
	}
	if out.JIT == "" {
		return runner{}, errors.New("GitHub returned an empty runner configuration")
	}
	return runner{name: name, id: out.Runner.ID, key: out.JIT}, nil
}

// A job is GitHub's record of one.
type job struct {
	ID         int64     `json:"id"`
	RunnerName string    `json:"runner_name"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at"`
}

// Heard looks up how long a runner's job waited, which needs the App to have
// the Actions permission, and warns of an old runner. GitHub removes a runner
// by itself once its job is done.
func (g *GitHub) Heard(ctx context.Context, rec *record, done bool) bool {
	if rec.RunID != "" {
		if d, err := g.QueueTime(ctx, *rec); err == nil {
			ms := d.Milliseconds()
			rec.QueueMS = &ms
		}
		g.warnOld(ctx, rec.Version)
	}
	return done
}

// QueueTime returns how long a job waited before its runner took it.
func (g *GitHub) QueueTime(ctx context.Context, rec record) (time.Duration, error) {
	j, err := g.job(ctx, rec)
	return max(0, j.StartedAt.Sub(j.CreatedAt)), err
}

// JobLog writes everything a job printed to out, as it arrives.
func (g *GitHub) JobLog(ctx context.Context, rec record, out io.Writer) error {
	j, err := g.job(ctx, rec)
	if err != nil {
		return err
	}
	owner, name, _ := strings.Cut(rec.Repository, "/")
	_, err = g.call(ctx, "GET", fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", owner, url.PathEscape(name), j.ID), nil, out)
	return err
}

// job finds the job a runner ran. It needs the App to have the Actions
// permission. The run's details come from the job itself, so only the
// target's own repositories are looked up.
func (g *GitHub) job(ctx context.Context, rec record) (job, error) {
	owner, name, _ := strings.Cut(rec.Repository, "/")
	target, _, _ := strings.Cut(g.Target, "/")
	id, err1 := strconv.ParseInt(rec.RunID, 10, 64)
	try, err2 := strconv.Atoi(rec.RunAttempt)
	if !strings.EqualFold(owner, target) || err1 != nil || err2 != nil {
		return job{}, errors.New("the job did not name its run")
	}
	var out struct {
		Jobs []job `json:"jobs"`
	}
	for page := 1; page == 1 || len(out.Jobs) == 100; page++ {
		out.Jobs = nil
		path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", owner, url.PathEscape(name), id, try, page)
		if _, err := g.call(ctx, "GET", path, nil, &out); err != nil {
			return job{}, err
		}
		for _, j := range out.Jobs {
			if j.RunnerName == mark+rec.Runner {
				return j, nil
			}
		}
	}
	return job{}, errors.New("the run has no job for this runner")
}

// Stop removes a runner. GitHub refuses if it is running a job.
func (g *GitHub) Stop(ctx context.Context, r runner) error {
	status, err := g.call(ctx, "DELETE", fmt.Sprintf("%s/%d", g.runnersPath(), r.id), nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// Check counts the runners, to prove the App can see them.
func (g *GitHub) Check(ctx context.Context) (string, error) {
	var out struct {
		Total int `json:"total_count"`
	}
	if _, err := g.call(ctx, "GET", g.runnersPath()+"?per_page=1", nil, &out); err != nil {
		return "", fmt.Errorf("GitHub refused the App\n%w", err)
	}
	return fmt.Sprintf("The App can manage runners for %s, which has %d registered right now.", g.Target, out.Total), nil
}

// versions finds the version in the name of a runner download, such as
// actions-runner-linux-x64-2.338.2.tar.gz.
var versions = regexp.MustCompile(`\d+\.\d+\.\d+`)

// warnOld says once a day if GitHub has a newer runner than the image's.
// After a while GitHub sends the old one no jobs.
func (g *GitHub) warnOld(ctx context.Context, have string) {
	g.mu.Lock()
	due := have != "" && time.Since(g.checked) > 24*time.Hour
	if due {
		g.checked = time.Now()
	}
	g.mu.Unlock()
	if !due {
		return
	}
	var out []struct {
		Filename string `json:"filename"`
	}
	if _, err := g.call(ctx, "GET", g.runnersPath()+"/downloads", nil, &out); err != nil || len(out) == 0 {
		return
	}
	if newest := versions.FindString(out[0].Filename); newest != "" && newest != have {
		slog.Warn("the image has an old GitHub runner. Rebuild it, as GitHub stops sending jobs to old runners.", "have", have, "newest", newest)
	}
}

func (g *GitHub) call(ctx context.Context, method, path string, body, out any) (int, error) {
	tok, err := g.installationToken(ctx)
	if err != nil {
		return 0, err
	}
	return g.do(ctx, method, path, "token "+tok, body, out)
}

// installationToken returns the App's token for its installation. Tokens
// last an hour, and a new one is fetched when fewer than five minutes remain.
func (g *GitHub) installationToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Until(g.expires) > 5*time.Minute {
		return g.token, nil
	}
	jwt, err := g.jwt(time.Now())
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if _, err := g.do(ctx, "POST", "/app/installations/"+g.InstallID+"/access_tokens", "Bearer "+jwt, nil, &out); err != nil {
		return "", err
	}
	g.token, g.expires = out.Token, out.ExpiresAt
	return g.token, nil
}

// jwt signs the short-lived token that identifies the App itself.
func (g *GitHub) jwt(now time.Time) (string, error) {
	var iss any = g.AppID
	if n, err := strconv.ParseInt(g.AppID, 10, 64); err == nil {
		iss = n
	}
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(), // allows for a little clock drift
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": iss,
	})
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString
	msg := b64([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64(claims)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return msg + "." + b64(sig), nil
}

func (g *GitHub) do(ctx context.Context, method, path, auth string, body, out any) (int, error) {
	req, err := request(ctx, method, g.API+path, auth, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return send(g.HTTP, &g.limit, req, out)
}

// request prepares a call, with body sent as JSON.
func request(ctx context.Context, method, address, auth string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, address, r)
	if err != nil {
		return nil, err
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "testpilot")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// send makes a call, unless GitHub is to be left alone, and reads the answer
// into out.
func send(client *http.Client, l *limit, req *http.Request, out any) (int, error) {
	if err := l.check(); err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		// The query stays out of the error, as a token can be in it.
		err := fmt.Errorf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, bytes.TrimSpace(msg))
		if wait, ok := refused(resp, msg); ok {
			err = fmt.Errorf("%w\n%w", l.rest(wait), err)
		}
		return resp.StatusCode, err
	}
	l.served()
	// GitHub sends logs as text, and everything else as JSON, which is not
	// read past 16 MB, far more than GitHub sends.
	if w, ok := out.(io.Writer); ok {
		_, err := io.Copy(w, resp.Body)
		return resp.StatusCode, err
	}
	// An answer of 202 or 204 has nothing in it.
	if out != nil && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
	}
	return resp.StatusCode, nil
}

// refused reports whether an answer says that GitHub has had too many calls,
// and how long it asks to be left alone, which is 0 if it does not say. It
// says so with a 429, or with a 403 that has one of these headers or speaks
// of a rate limit, as
// https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
// lays out.
func refused(resp *http.Response, msg []byte) (time.Duration, bool) {
	h := resp.Header
	spent := h.Get("X-RateLimit-Remaining") == "0"
	limited := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
		(spent || h.Get("Retry-After") != "" || bytes.Contains(bytes.ToLower(msg), []byte("rate limit")))
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		return time.Duration(s) * time.Second, limited
	}
	if at, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && spent {
		return time.Until(time.Unix(at, 0)), limited
	}
	return 0, limited
}

// loadKey reads the App's private key. GitHub issues PKCS #1 keys, and PKCS #8
// works too.
func loadKey(path string) (*rsa.PrivateKey, error) {
	if path == "" {
		return nil, errors.New("not set")
	}
	if fi, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		slog.Warn("other users can read the private key, chmod it to 600", "path", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("it is not a PEM file")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("it is not an RSA key")
	}
	return rk, nil
}
