package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// These are what testpilot help setup has people make on a Linux host. remove
// deletes them and no other path, and only the tests change them.
var (
	hostEtc  = "/etc/testpilot"
	hostOpt  = "/opt/testpilot"
	hostHome = "/var/lib/testpilot"
	hostUnit = "/etc/systemd/system/testpilot@.service"
	hostBin  = "/usr/local/bin/testpilot"
	isRoot   = func() bool { return os.Geteuid() == 0 }
)

// A step removes one thing that setup made, or that a pool did. One
// without a name removes nothing, and is not listed.
type step struct {
	what string // as the list names it
	do   func() error
	must bool // whether nothing after it may go if it fails
}

// A removal is what remove found on this host, in the order it goes.
type removal struct {
	steps []step
	busy  int    // jobs that are running
	page  string // where a person deletes the App on GitHub
	left  string // what a service script says is still at its service
}

func (r *removal) add(what string, do func() error) {
	r.steps = append(r.steps, step{what: what, do: do})
}

// remove takes Testpilot off a Linux host. It undoes what testpilot help
// setup has people do, and leaves Docker, QEMU and images of their own.
func remove(args []string, in io.Reader, out io.Writer) error {
	switch {
	case runtime.GOOS != "linux":
		return errors.New("testpilot remove is for Linux. On this system, testpilot help setup shows how to remove Testpilot.")
	case len(args) > 0:
		return errors.New("testpilot remove takes no arguments")
	case !isRoot():
		return errors.New("testpilot remove must be run as root, such as\n  sudo testpilot remove")
	}
	r := survey()
	if r.steps == nil {
		fmt.Fprintln(out, "There is nothing of Testpilot's to remove from this host.")
		return nil
	}
	fmt.Fprint(out, "This takes Testpilot off this host. It removes\n\n")
	for _, s := range r.steps {
		if s.what != "" {
			fmt.Fprintln(out, "    "+s.what)
		}
	}
	fmt.Fprintln(out, "\nDocker and QEMU stay, and so do images that are not Testpilot's.")
	if r.busy > 0 {
		jobs, them := fmt.Sprint(r.busy, " jobs are"), "them"
		if r.busy == 1 {
			jobs, them = "1 job is", "it"
		}
		fmt.Fprintf(out, "%s running and will be cut off. To let %s finish, run testpilot drain first.\n", jobs, them)
	}
	fmt.Fprint(out, "\nRemove all of this? [y/N] ")
	answer, _ := bufio.NewReader(in).ReadString('\n')
	if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
		fmt.Fprintln(out, "Nothing was removed.")
		return nil
	}

	// A step that fails does not stop the ones after it, unless they would
	// take away what it needs to be tried again.
	var errs []error
	for _, s := range r.steps {
		if s.what != "" {
			fmt.Fprintf(out, "Removing %s.\n", s.what)
		}
		err := s.do()
		errs = append(errs, err)
		if err != nil && s.must {
			break
		}
	}
	if r.left != "" {
		fmt.Fprintf(out, "\n%s\n", r.left)
	}
	if r.page != "" {
		fmt.Fprintf(out, "\nGitHub still lists the App, which only a person can delete. Open\n  %s\nand press Delete GitHub App.\n", r.page)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("some of Testpilot is still here\n%w", err)
	}
	fmt.Fprintln(out, "Testpilot is removed.")
	return nil
}

// survey finds what is on this host. Whatever is not there gets no step, so a
// host that is half set up, or half removed, can be finished.
func survey() *removal {
	r := &removal{}
	slots, _ := running(filepath.Join(hostHome, "logs"))
	for _, s := range slots {
		if s.State == "busy" {
			r.busy++
		}
	}

	// The pools stop first, and take their runners off GitHub as they do.
	// That needs the App, as deleting their scale sets does, so its
	// installation goes after those, and its key last.
	if units := words("systemctl", "list-units", "--all", "--plain", "--no-legend", "testpilot@*"); units != nil {
		r.add("the pools "+strings.Join(units, ", "), func() error {
			return change("systemctl", slices.Concat([]string{"disable", "--now"}, units)...)
		})
	}
	// A pool that got its jobs through a runner scale set left it on GitHub
	// for the jobs that wait. Its name has this host's and the pool's with a
	// dot between, which no other host's has and Testpilot Cloud's never do,
	// and one that another program made is never taken for it. Only the App
	// can delete it, so the App and its key stay if GitHub will not.
	pools, _ := filepath.Glob(filepath.Join(hostEtc, "pools", "*.env"))
	for _, pool := range pools {
		vars, _ := readFiles([]string{filepath.Join(hostEtc, "host.env"), pool})
		if cmp.Or(vars["SERVICE"], "github") != "github" || vars["GITHUB_SCALE_SET"] != "on" {
			continue
		}
		e := env{vars: vars}
		set := newScaleSet(e.github(), config{Host: hostName(), Pool: vars["POOL"]})
		r.steps = append(r.steps, step{what: "the runner scale set " + set.name + " on GitHub", must: true, do: func() error {
			err := errors.Join(e.errs...)
			if err == nil {
				err = set.drop(context.Background())
			}
			if err != nil {
				err = fmt.Errorf("GitHub did not delete the runner scale set %s, so the rest stays, and testpilot remove can be run again. To leave the scale set on GitHub, turn GITHUB_SCALE_SET off in %s first.\n%w", set.name, pool, err)
			}
			return err
		}})
	}
	if _, err := os.Lstat(hostUnit); err == nil {
		r.add("the service "+hostUnit, func() error {
			return errors.Join(os.RemoveAll(hostUnit), change("systemctl", "daemon-reload"))
		})
	}

	vars, _ := readFiles([]string{filepath.Join(hostEtc, "host.env")})
	e := env{vars: vars}
	svc := e.service(config{Host: hostName()})
	// A pool deletes its runners as it stops, but not the ones that an
	// earlier crash left. A script is asked about those now, while it and
	// its settings are still here.
	if s, ok := svc.(*script); ok && e.errs == nil {
		r.add("", func() error {
			r.left = s.left(context.Background(), hostName())
			return nil
		})
	}
	g, _ := svc.(*GitHub)
	if s, ok := svc.(*scaleSet); ok {
		g = s.gh
	}
	if g != nil && g.InstallID != "" {
		r.add("the App's installation on GitHub, for "+g.Target, func() (err error) {
			if e.errs != nil {
				return errors.Join(e.errs...)
			}
			if r.page, err = g.uninstall(context.Background()); err != nil {
				err = fmt.Errorf("GitHub did not remove the App's installation\n%w", err)
			}
			return err
		})
	}

	for _, family := range []string{"inet", "bridge"} {
		if words("nft", "list", "table", family, "testpilot") != nil {
			r.add("the firewall table "+family+" testpilot", func() error {
				return change("nft", "delete", "table", family, "testpilot")
			})
		}
	}

	if words("docker", "network", "inspect", "--format", "{{.Name}}", "testpilot") != nil {
		r.add("Docker's network testpilot", func() error {
			// A container that is still on the network would keep it there.
			var err error
			if left := words("docker", "network", "inspect", "--format", "{{range .Containers}}{{println .Name}}{{end}}", "testpilot"); left != nil {
				err = change("docker", slices.Concat([]string{"rm", "-f"}, left)...)
			}
			return errors.Join(err, change("docker", "network", "rm", "testpilot"))
		})
	}
	images := func() []string {
		return words("docker", "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=testpilot/*")
	}
	if names := images(); names != nil {
		r.add("Docker's images "+strings.Join(names, ", "), func() error {
			// They are listed again, as a job that failed since may have
			// been kept as one more.
			return change("docker", slices.Concat([]string{"rmi"}, images())...)
		})
	}

	if words("id", "-u", "testpilot") != nil {
		r.add("the user testpilot", func() error { return change("userdel", "testpilot") })
	}
	for _, path := range []string{hostEtc, hostOpt, hostHome, hostBin} {
		if _, err := os.Lstat(path); err == nil {
			// The size is shown, as the disks of virtual machines can be large.
			what := strings.Join(slices.Concat([]string{path}, words("du", "-sh", path)), ", ")
			r.add(what, func() error { return os.RemoveAll(path) })
		}
	}
	return r
}

// words runs a program, and returns the first word of each line it prints.
// One that fails, or is not installed, has found nothing.
func words(name string, args ...string) (found []string) {
	out, _ := exec.Command(name, args...).Output()
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) > 0 {
			found = append(found, f[0])
		}
	}
	return found
}

// change runs a program that changes the host, and that says for itself what
// went wrong.
func change(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s failed, %w", name, strings.Join(args, " "), err)
	}
	return nil
}

// uninstall takes the App off the target's account. It returns the page where
// a person deletes the App itself, which GitHub's API cannot do.
func (g *GitHub) uninstall(ctx context.Context) (string, error) {
	jwt, err := g.jwt(time.Now())
	if err != nil {
		return "", err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if _, err := g.do(ctx, "GET", "/app", "Bearer "+jwt, nil, &app); err != nil {
		return "", err
	}
	page := "https://github.com"
	if owner, _, personal := strings.Cut(g.Target, "/"); !personal {
		page += "/organizations/" + owner
	}
	page += "/settings/apps/" + app.Slug + "/advanced"
	status, err := g.do(ctx, "DELETE", "/app/installations/"+url.PathEscape(g.InstallID), "Bearer "+jwt, nil, nil)
	if status == http.StatusNotFound {
		err = nil // it is already gone
	}
	return page, err
}
