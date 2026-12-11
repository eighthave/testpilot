package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A scaleSet is a runner scale set, which is GitHub's other way to hand out
// jobs, and the one its own Actions Runner Controller uses. It has a name and
// the pool's labels, and its runners are made through it.
//
// GitHub publishes the protocol as a Go client, at
// https://github.com/actions/scaleset, and this speaks it the same way.
type scaleSet struct {
	gh     *GitHub
	name   string   // which names the host and the pool, so that no other pool has it
	labels []string // what jobs ask for
	marks  []string // the host's and the pool's names, which are among them

	limit   limit // of the Actions service, which has the scale sets
	auth    sync.Mutex
	address string    // of the Actions service
	token   string    // for it
	expires time.Time // when the token runs out
}

// site is GitHub's web address, which is the API's without its api part.
func (g *GitHub) site() string {
	u, err := url.Parse(g.API)
	if err != nil {
		return g.API
	}
	if host, ok := strings.CutPrefix(u.Host, "api."); ok && u.Path == "" {
		u.Host = host
	}
	u.Path = ""
	return u.String()
}

// signIn returns the address of the Actions service and a token for it. The
// token comes in exchange for one that could register a runner, and says for
// itself when it runs out.
func (s *scaleSet) signIn(ctx context.Context) (address, token string, err error) {
	s.auth.Lock()
	defer s.auth.Unlock()
	if time.Until(s.expires) > time.Minute {
		return s.address, s.token, nil
	}
	g := s.gh
	var reg struct {
		Token string `json:"token"`
	}
	if _, err := g.call(ctx, "POST", g.runnersPath()+"/registration-token", nil, &reg); err != nil {
		return "", "", err
	}
	var out struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}
	body := map[string]string{"url": g.site() + "/" + g.Target, "runner_event": "register"}
	// GitHub can take a moment to know a token it has just made.
	for try := 1; ; try++ {
		status, err := g.do(ctx, "POST", "/actions/runner-registration", "RemoteAuth "+reg.Token, body, &out)
		if err == nil {
			break
		}
		if status != http.StatusUnauthorized && status != http.StatusForbidden || try == 4 || errors.As(err, &resting{}) {
			return "", "", err
		}
		select {
		case <-ctx.Done():
			return "", "", err
		case <-time.After(time.Second):
		}
	}
	expires, err := expiry(out.Token)
	if err != nil || out.URL == "" {
		return "", "", errors.New("GitHub gave no address or token for its Actions service")
	}
	s.address, s.token, s.expires = out.URL, out.Token, expires
	return s.address, s.token, nil
}

// expiry reads when a token runs out, from the claims in its middle part.
func expiry(token string) (time.Time, error) {
	var claims struct {
		Exp float64 `json:"exp"`
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("not a signed token")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(b, &claims)
	}
	if err == nil && claims.Exp == 0 {
		err = errors.New("the token does not say when it runs out")
	}
	return time.Unix(int64(claims.Exp), 0), err
}

// ask calls the Actions service.
func (s *scaleSet) ask(ctx context.Context, method, path string, query url.Values, body, out any) (int, error) {
	address, token, err := s.signIn(ctx)
	if err != nil {
		return 0, err
	}
	u, err := url.Parse(address)
	if err != nil {
		return 0, err
	}
	q := url.Values{"api-version": {"6.0-preview"}}
	maps.Copy(q, query)
	u = u.JoinPath("_apis", path)
	u.RawQuery = q.Encode()
	req, err := request(ctx, method, u.String(), "Bearer "+token, body)
	if err != nil {
		return 0, err
	}
	status, err := send(s.gh.HTTP, &s.limit, req, out)
	if status == http.StatusUnauthorized {
		// The token is no good before its time, so the next call signs in.
		s.auth.Lock()
		s.expires = time.Time{}
		s.auth.Unlock()
	}
	return status, err
}

const scaleSets = "runtime/runnerscalesets"

// A label of a scale set, as GitHub writes it.
type label struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// find returns GitHub's number for the scale set and the labels it has, or 0
// if the runner group has none of its name. A set of its name is the pool's
// only if it has the host's and the pool's names as labels, as the pool
// gives its own, so that one that another program made, such as the Actions
// Runner Controller with only its name as a label, is never changed or
// deleted. GitHub's own mark cannot tell them apart. It lists every set as
// ephemeral, as was seen on GitHub on December 13, 2026, on sets made with
// disableUpdate alone.
func (s *scaleSet) find(ctx context.Context) (int, []label, error) {
	var out struct {
		Value []struct {
			ID     int     `json:"id"`
			Name   string  `json:"name"`
			Labels []label `json:"labels"`
		} `json:"value"`
	}
	q := url.Values{"runnerGroupId": {strconv.Itoa(s.gh.GroupID)}, "name": {s.name}}
	if _, err := s.ask(ctx, "GET", scaleSets, q, nil, &out); err != nil {
		return 0, nil, err
	}
	for _, v := range out.Value {
		if v.Name != s.name {
			continue
		}
		for _, m := range s.marks {
			if !slices.Contains(names(v.Labels), strings.ToLower(m)) {
				return 0, nil, fmt.Errorf("the runner scale set %s was made by another program, so this pool leaves it alone. Give the pool another name", s.name)
			}
		}
		return v.ID, v.Labels, nil
	}
	return 0, nil, nil
}

// names returns the names of some labels in order, whatever their case.
func names(labels []label) []string {
	var found []string
	for _, l := range labels {
		found = append(found, strings.ToLower(l.Name))
	}
	slices.Sort(found)
	return found
}

// ensure finds the scale set, or makes it. One whose labels are not the
// pool's is made anew, as GitHub goes by the labels a scale set was made
// with.
func (s *scaleSet) ensure(ctx context.Context) (int, error) {
	id, has, err := s.find(ctx)
	if err != nil {
		return 0, err
	}
	if id != 0 && !slices.Equal(names(has), names(labelsOf(slices.Concat(s.labels, []string{s.name})))) {
		slog.Info("making the runner scale set anew, for the pool's labels", "scale_set", s.name, "had", names(has))
		if err := s.deleteSet(ctx, id); err != nil {
			return 0, err
		}
		id = 0
	}
	if id == 0 {
		if id, err = s.makeSet(ctx, s.name, s.labels...); err != nil {
			return 0, err
		}
		slog.Info("the runner scale set on GitHub is ready", "scale_set", s.name, "runner_group", s.gh.GroupID)
	}
	return id, nil
}

// labelsOf gives labels as GitHub writes them.
func labelsOf(names []string) []label {
	var ls []label
	for _, l := range names {
		ls = append(ls, label{l, "System"})
	}
	return ls
}

// makeSet makes a scale set with some labels, and its name as one more. A
// job then reaches it by either, as GitHub gives a set the jobs whose labels
// are all among those it was made with. Its runners keep the version their
// image has.
func (s *scaleSet) makeSet(ctx context.Context, name string, labels ...string) (int, error) {
	labels = slices.Concat(labels, []string{name})
	var out struct {
		ID     int     `json:"id"`
		Labels []label `json:"labels"`
	}
	body := map[string]any{
		"name":          name,
		"runnerGroupId": s.gh.GroupID,
		"labels":        labelsOf(labels),
		"RunnerSetting": map[string]bool{"disableUpdate": true},
	}
	if _, err := s.ask(ctx, "POST", scaleSets, nil, body, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, errors.New("GitHub gave the scale set no number")
	}
	if !slices.Equal(names(out.Labels), names(labelsOf(labels))) {
		slog.Warn("GitHub did not give the scale set the pool's labels, so jobs must ask for it by its name", "scale_set", name, "has", names(out.Labels))
	}
	return out.ID, nil
}

// deleteSet deletes a scale set by its number. One that is gone already is not
// an error.
func (s *scaleSet) deleteSet(ctx context.Context, id int) error {
	status, err := s.ask(ctx, "DELETE", fmt.Sprintf("%s/%d", scaleSets, id), nil, nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

// drop deletes the scale set, if a pool made it. Jobs that wait for it no
// longer have anywhere to go, so a pool never does this to its own.
func (s *scaleSet) drop(ctx context.Context) error {
	id, _, err := s.find(ctx)
	if err == nil && id != 0 {
		err = s.deleteSet(ctx, id)
	}
	return err
}

// Check says what GitHub's own check does, proves that this host may make
// and delete a scale set, and says what jobs must ask for.
func (s *scaleSet) Check(ctx context.Context) (string, error) {
	found, err := s.gh.Check(ctx)
	if err != nil {
		return "", err
	}
	id, has, err := s.find(ctx)
	if err != nil {
		return "", fmt.Errorf("GitHub refused to show its runner scale sets\n%w", err)
	}
	// One that no job asks for is made and deleted.
	trial := s.name + ".check"
	tid, err := s.makeSet(ctx, trial)
	if err == nil {
		err = s.deleteSet(ctx, tid)
	}
	if err != nil {
		return "", fmt.Errorf("GitHub did not let this host make and delete the runner scale set %s, so the pool cannot get its jobs through one\n%w", trial, err)
	}
	state := "is in"
	if id == 0 {
		state, has = "will be made when the pool starts, in", labelsOf(slices.Concat(s.labels, []string{s.name}))
	}
	return fmt.Sprintf("%s\nGitHub let this host make and delete a runner scale set.\nThe pool gets its jobs through the runner scale set %s, which %s runner group %d, with the labels %s. Jobs reach it by the pool's labels as before, or by its name, as in\n  runs-on: %s",
		found, s.name, state, s.gh.GroupID, strings.Join(names(has), ", "), s.name), nil
}
