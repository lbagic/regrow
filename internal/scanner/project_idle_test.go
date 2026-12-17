package scanner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lbagic/regrow/internal/engine"
)

// projectFixture is a fixture home whose projects each hold a
// node_modules, all two days old but for what a case changes.
type projectFixture struct {
	home, ws string
	now      time.Time
	old      time.Time
}

func newProjectFixture(t *testing.T) projectFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	return projectFixture{home: home, ws: filepath.Join(home, "workspace"), now: now, old: now.Add(-48 * time.Hour)}
}

// project plants rel/package.json and rel/<modules>/node_modules/dep,
// with a .git folder whose HEAD moved at the old time when git is set,
// and dates every file, and the node_modules folder, to the old time.
func (p projectFixture) project(t *testing.T, rel, modules string, git bool) string {
	t.Helper()
	dir := filepath.Join(p.ws, rel)
	files := []string{filepath.Join(dir, "package.json"), filepath.Join(dir, modules, "node_modules", "dep", "index.js")}
	if git {
		files = append(files, filepath.Join(dir, ".git", "HEAD"), filepath.Join(dir, ".git", "logs", "HEAD"))
	}
	for _, f := range files {
		touch(t, f)
		p.date(t, f, p.old)
	}
	p.date(t, filepath.Join(dir, modules, "node_modules"), p.old)
	return filepath.Join(dir, modules, "node_modules")
}

func (p projectFixture) date(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func (p projectFixture) scan(t *testing.T, procs processes) (offered []string, f engine.Finding) {
	t.Helper()
	host := engine.Host{OS: "darwin", Home: p.home}
	s := New(host)
	s.Queries = nil
	s.running = func(context.Context) (*runningSet, error) {
		return &runningSet{w: testWalker(), procs: procs, now: func() time.Time { return p.now }}, nil
	}
	f = s.Scan(context.Background(), []engine.Rule{catalogRule(t, "node-modules-dirs")})[0]
	if f.Err != "" {
		t.Fatalf("scan error: %s", f.Err)
	}
	for _, it := range f.Items {
		offered = append(offered, it.Path)
	}
	return offered, f
}

// TestNodeModulesProjectInUse: node-modules-dirs offers a project's
// node_modules only while no process works in the project and nothing
// in it changed for a day, and judges the item again right before the
// move.
func TestNodeModulesProjectInUse(t *testing.T) {
	p := newProjectFixture(t)
	idle := p.project(t, "idle", "", true)
	plain := p.project(t, "plain", "", false)
	// A process working at the top of a repository keeps the
	// node_modules of a package below it: the repository is the project.
	live := p.project(t, "live", "web", true)
	edited := p.project(t, "edited", "", true)
	p.date(t, filepath.Join(p.ws, "edited", "package.json"), p.now.Add(-time.Hour))
	committed := p.project(t, "committed", "", true)
	p.date(t, filepath.Join(p.ws, "committed", ".git", "logs", "HEAD"), p.now.Add(-time.Hour))
	installed := p.project(t, "installed", "", true)
	p.date(t, installed, p.now.Add(-time.Hour))
	// A dev server started by its path from elsewhere names the project.
	named := p.project(t, "named", "", false)

	procs := processes{
		cwds: []string{filepath.Join(p.ws, "live")},
		args: []string{"node " + filepath.Join(p.ws, "named", "server.js")},
	}
	got, _ := p.scan(t, procs)
	if want := []string{idle, plain}; !reflect.DeepEqual(got, want) {
		t.Fatalf("offered %v\nwant %v (kept: %v %v %v %v %v)", got, want, live, edited, committed, installed, named)
	}

	t.Run("a day later the edited project is idle", func(t *testing.T) {
		later := p
		later.now = p.now.Add(24 * time.Hour)
		got, _ := later.scan(t, procs)
		for _, want := range []string{edited, committed, installed} {
			if !strings.Contains(strings.Join(got, "\n"), want) {
				t.Errorf("a day later %s is not offered: %v", want, got)
			}
		}
	})

	t.Run("judged again before the move", func(t *testing.T) {
		r := catalogRule(t, "node-modules-dirs")
		if r.PreAction != engine.PreActionRunningRecheck {
			t.Fatalf("pre_action = %q, want %q", r.PreAction, engine.PreActionRunningRecheck)
		}
		host := engine.Host{Home: p.home}
		read := func(procs processes) func(context.Context) (*runningSet, error) {
			return func(context.Context) (*runningSet, error) {
				return &runningSet{w: testWalker(), procs: procs, now: func() time.Time { return p.now }}, nil
			}
		}
		if err := recheckRunningOn(context.Background(), host, r, idle, read(processes{})); err != nil {
			t.Fatalf("recheck of an idle project: %v", err)
		}
		started := processes{cwds: []string{filepath.Join(p.ws, "idle", "src")}}
		err := recheckRunningOn(context.Background(), host, r, idle, read(started))
		if err == nil || !strings.Contains(err.Error(), "a running process works in it") {
			t.Fatalf("recheck after a process started in the project = %v, want a refusal", err)
		}
		touch(t, filepath.Join(p.ws, "idle", "src", "new.js"))
		err = recheckRunningOn(context.Background(), host, r, idle, read(processes{}))
		if err == nil || !strings.Contains(err.Error(), "changed in the last 24h") {
			t.Fatalf("recheck after a file changed = %v, want a refusal", err)
		}
	})
}

// TestNodeModulesUnderLinkedRoot: ps and lsof print a process's folder
// by its real path, so a root reached through a link must still match
// the process working in its project.
func TestNodeModulesUnderLinkedRoot(t *testing.T) {
	p := newProjectFixture(t)
	real := filepath.Join(p.home, "real-workspace")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, p.ws); err != nil {
		t.Fatal(err)
	}
	nm := p.project(t, "app", "", true)
	if got, _ := p.scan(t, processes{}); !reflect.DeepEqual(got, []string{nm}) {
		t.Fatalf("idle project under a linked root: offered %v, want %s", got, nm)
	}
	if got, _ := p.scan(t, processes{cwds: []string{filepath.Join(real, "app", "src")}}); len(got) != 0 {
		t.Fatalf("offered %v while a process works in the project's real path", got)
	}
}

// TestProjectIdleNeedsDiscover: the project search is bounded by the
// rule's discover roots, so a rule without them is refused at load.
func TestProjectIdleNeedsDiscover(t *testing.T) {
	r := catalogRule(t, "node-modules-dirs")
	r.Discover = nil
	r.Paths = map[string][]engine.PathEntry{"darwin": {{Path: "~/x/node_modules"}}}
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "project_idle needs discover") {
		t.Fatalf("validate = %v, want project_idle refused without discover", err)
	}
}
