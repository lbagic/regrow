package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lbagic/regrow/internal/engine"
	"github.com/lbagic/regrow/internal/executor"
	"github.com/lbagic/regrow/internal/oplog"
	"github.com/lbagic/regrow/internal/trash"
)

// Synthetic sessions of the numbered layout, one per role.
const (
	nidOlder    = "10000000-0000-4000-8000-000000000001"
	nidEnded    = "10000000-0000-4000-8000-000000000002"
	nidYoungest = "10000000-0000-4000-8000-000000000003"
	nidFresh    = "10000000-0000-4000-8000-000000000004"
	nidChat     = "10000000-0000-4000-8000-000000000005"
	nidRunning  = "10000000-0000-4000-8000-000000000006"
	nidWorktree = "10000000-0000-4000-8000-000000000007"
	nidShared   = "10000000-0000-4000-8000-000000000008"
	nidResumed  = "10000000-0000-4000-8000-000000000009"
	nidInside   = "10000000-0000-4000-8000-00000000000a"
	nidLeft     = "10000000-0000-4000-8000-00000000000b"
)

// addLeftover puts in the doomed folder what a delete of s/<num> left,
// changed at age, and the transcript of its session id, which names
// the folder's own path, changed at chat.
func addLeftover(t *testing.T, real, config, num, id string, age, chat time.Time) string {
	t.Helper()
	left := filepath.Join(real, doomedDir, numberedDir+"."+num+".0badf00d")
	writeFile(t, filepath.Join(left, "scratchpad", "out.bin"), 500_000)
	ageTree(t, left, age)
	transcript := filepath.Join(config, "projects", projDir, id+".jsonl")
	writeText(t, transcript, transcriptLines(filepath.Join(real, numberedDir, num, "scratchpad")))
	setAge(t, transcript, chat)
	return left
}

// numbered is one s/<number> folder of the fixture: the session that
// names it, its scratch's age and size, and its transcript's age.
type numbered struct {
	num        string
	id         string
	scratchAge time.Duration
	chatAge    time.Duration
	bytes      int
}

var numberedRoles = []numbered{
	{"100000000001", nidOlder, 96 * time.Hour, 96 * time.Hour, 3_000_000},
	{"100000000002", nidEnded, 72 * time.Hour, 72 * time.Hour, 2_000_000},
	{"100000000003", nidYoungest, 48 * time.Hour, 48 * time.Hour, 1_000_000},
	{"100000000004", nidFresh, 72 * time.Hour, 72 * time.Hour, 1_000_000},
	{"100000000005", nidChat, 72 * time.Hour, 2 * time.Hour, 1_000_000},
	{"100000000006", nidRunning, 72 * time.Hour, 72 * time.Hour, 1_000_000},
	{"100000000007", nidWorktree, 72 * time.Hour, 72 * time.Hour, 1_000_000},
	{"100000000008", nidShared, 72 * time.Hour, 72 * time.Hour, 1_000_000},
	{"100000000010", nidInside, 72 * time.Hour, 72 * time.Hour, 1_000_000},
}

// transcriptLines is what a transcript holds around the field that names
// its scratch: a message that quotes the field for another folder, its
// quotes escaped, which names nothing.
func transcriptLines(scratch ...string) string {
	var b strings.Builder
	b.WriteString(`{"type":"user","message":{"content":"see \"scratchpadDirectory\":\"/elsewhere/s/999999999999/scratchpad\""}}` + "\n")
	for _, s := range scratch {
		fmt.Fprintf(&b, `{"type":"attachment","attachment":{"type":"env","scratchpadDirectory":"%s"}}`+"\n", s)
	}
	return b.String()
}

func setAge(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// numberedFixture lays out a fixture $HOME, whose config folder holds
// the transcripts, and a fixture scratch root in its own temp folder,
// reached through a symlink as /tmp is. It returns the root as given,
// its real path and the config folder.
func numberedFixture(t *testing.T, now time.Time) (root, real, home, config string) {
	t.Helper()
	tmp := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmp, "private-tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private-tmp", filepath.Join(tmp, "tmp")); err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(tmp, "tmp", "claude-1000")
	home = filepath.Join(tmp, "home")
	config = filepath.Join(home, ".claude")
	realTmp, err := filepath.EvalSymlinks(filepath.Join(tmp, "private-tmp"))
	if err != nil {
		t.Fatal(err)
	}
	real = filepath.Join(realTmp, "claude-1000")
	sdir := filepath.Join(real, numberedDir)
	repo := filepath.Join(tmp, "repo", ".git", "worktrees", "wt")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, r := range numberedRoles {
		folder := filepath.Join(sdir, r.num)
		writeFile(t, filepath.Join(folder, "scratchpad", "out.bin"), r.bytes)
		if r.id == nidWorktree {
			writeText(t, filepath.Join(folder, "scratchpad", "wt", ".git"), "gitdir: "+repo+"\n")
		}
		ageTree(t, folder, now.Add(-r.scratchAge))
		transcript := filepath.Join(config, "projects", projDir, r.id+".jsonl")
		writeText(t, transcript, transcriptLines(filepath.Join(folder, "scratchpad")))
		setAge(t, transcript, now.Add(-r.chatAge))
	}
	// The oldest session left a Go module cache, whose folders are
	// read-only.
	modDir := filepath.Join(sdir, "100000000001", "scratchpad", "mod", "pkg@v1")
	writeFile(t, filepath.Join(modDir, "f.go"), 100)
	ageTree(t, filepath.Join(sdir, "100000000001"), now.Add(-96*time.Hour))
	for _, d := range []string{modDir, filepath.Dir(modDir)} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	}
	// The fresh session wrote into its scratch an hour ago.
	fresh := filepath.Join(sdir, "100000000004", "scratchpad", "out.bin")
	setAge(t, fresh, now.Add(-time.Hour))
	// A running session resumed into the shared folder: its transcript
	// names it beside the ended session's.
	resumed := filepath.Join(config, "projects", otherDir, nidResumed+".jsonl")
	writeText(t, resumed, transcriptLines(filepath.Join(sdir, "100000000008", "scratchpad")))
	setAge(t, resumed, now.Add(-72*time.Hour))
	// A folder no transcript names, and folders under s/ that are not a
	// session's.
	writeFile(t, filepath.Join(sdir, "100000000099", "scratchpad", "x"), 1000)
	ageTree(t, filepath.Join(sdir, "100000000099"), now.Add(-72*time.Hour))
	writeFile(t, filepath.Join(sdir, "other-tool", "engine.mjs"), 1000)
	ageTree(t, filepath.Join(sdir, "other-tool"), now.Add(-72*time.Hour))
	return root, real, home, config
}

func numberedLive(real, config string) func(context.Context) (liveness, error) {
	return func(context.Context) (liveness, error) {
		return liveness{
			sessions: map[string]bool{nidRunning: true, nidResumed: true},
			paths:    []string{filepath.Join(real, numberedDir, "100000000010", "scratchpad", "server")},
			configs:  []string{config},
		}, nil
	}
}

func TestAgentSessionsNumberedLayout(t *testing.T) {
	now := time.Now()
	root, real, _, config := numberedFixture(t, now)
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	ended, err := a.Ended(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := a.Kept(context.Background())

	var gotEnded []string
	for _, it := range ended {
		gotEnded = append(gotEnded, filepath.Base(it.Path))
		if !strings.HasPrefix(it.Path, real+"/") {
			t.Errorf("item path %q: want it under the real root %q", it.Path, real)
		}
	}
	slices.Sort(gotEnded)
	if want := []string{"100000000001", "100000000002", "100000000003"}; !slices.Equal(gotEnded, want) {
		t.Errorf("ended = %v, want %v", gotEnded, want)
	}
	for _, it := range ended {
		if filepath.Base(it.Path) == "100000000002" {
			if want := "session " + nidEnded[:8] + " · " + projDir + " · s/100000000002"; it.Label != want {
				t.Errorf("label = %q, want %q", it.Label, want)
			}
		}
	}

	wantKept := map[string]string{
		"100000000004": "scratch changed within 24h",
		"100000000005": "transcript changed within 24h",
		"100000000006": "running",
		"100000000007": "holds git worktree scratchpad/wt; remove the worktree first",
		"100000000008": "running",
		"100000000010": "a running process works inside it",
		"100000000099": "no session's transcript names it",
	}
	got := map[string]string{}
	for _, it := range kept {
		got[filepath.Base(it.Path)] = it.Label
	}
	if len(got) != len(wantKept) {
		t.Errorf("kept %v, want %d folders", slices.Sorted(func(yield func(string) bool) {
			for k := range got {
				if !yield(k) {
					return
				}
			}
		}), len(wantKept))
	}
	for num, reason := range wantKept {
		if label, ok := got[num]; !ok || !strings.HasSuffix(label, " — "+reason) {
			t.Errorf("s/%s kept as %q, want reason %q", num, label, reason)
		}
	}
	if label := got["100000000008"]; !strings.Contains(label, " and 1 more") {
		t.Errorf("shared folder label %q, want both sessions counted", label)
	}
}

// A transcript that cannot be read could name any numbered folder.
func TestAgentSessionsNumberedUnreadableTranscript(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	now := time.Now()
	root, real, _, config := numberedFixture(t, now)
	locked := filepath.Join(config, "projects", otherDir, "20000000-0000-4000-8000-000000000001.jsonl")
	writeText(t, locked, "{}\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	ended, err := a.Ended(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ended) != 0 {
		t.Errorf("ended %d numbered folders with a transcript unread, want none", len(ended))
	}
	kept, _ := a.Kept(context.Background())
	for _, it := range kept {
		if filepath.Base(it.Path) == "100000000002" && !strings.HasSuffix(it.Label, "which session it is cannot be told") {
			t.Errorf("label %q, want the unread transcript as the reason", it.Label)
		}
	}
}

// A transcript last written before the oldest folder was made is not
// read: it cannot name a folder made after it.
func TestAgentSessionsNumberedReadsOnlyTranscriptsSinceTheFolders(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("folder birth times are read on macOS only")
	}
	now := time.Now()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(real, "claude-1000")
	folder := filepath.Join(root, numberedDir, "100000000001")
	writeFile(t, filepath.Join(folder, "scratchpad", "x"), 1000)
	config := filepath.Join(real, "home", ".claude")
	transcript := filepath.Join(config, "projects", projDir, nidOlder+".jsonl")
	writeText(t, transcript, transcriptLines(filepath.Join(folder, "scratchpad")))
	setAge(t, transcript, now.Add(-72*time.Hour))
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	kept, err := a.Kept(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || !strings.HasSuffix(kept[0].Label, "no session's transcript names it") {
		t.Errorf("kept %+v, want the folder unnamed", kept)
	}
}

func TestRecheckNumberedScratch(t *testing.T) {
	now := time.Now()
	_, real, _, config := numberedFixture(t, now)
	a := &agentSessions{Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	sdir := filepath.Join(real, numberedDir)
	if err := a.recheck(context.Background(), filepath.Join(sdir, "100000000002")); err != nil {
		t.Errorf("recheck of an ended folder: %v", err)
	}
	for num, why := range map[string]string{
		"100000000006": "running",
		"100000000004": "scratch changed within 24h",
		"100000000099": "no session's transcript names it",
	} {
		err := a.recheck(context.Background(), filepath.Join(sdir, num))
		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("recheck of s/%s = %v, want it kept: %s", num, err, why)
		}
	}
	if err := a.recheck(context.Background(), filepath.Join(sdir, "other-tool")); err == nil {
		t.Error("recheck of a folder that is not a session's passed")
	}
	// Resumed since the scan: its transcript changed a moment ago.
	setAge(t, filepath.Join(config, "projects", projDir, nidEnded+".jsonl"), now)
	if err := a.recheck(context.Background(), filepath.Join(sdir, "100000000002")); err == nil || !strings.Contains(err.Error(), "transcript changed within 24h") {
		t.Errorf("recheck of a resumed session = %v, want it kept", err)
	}
}

func TestNamedScratch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	want := []string{"/r/s/1/scratchpad", "/r/s/2/scratchpad"}
	// The second field straddles the first chunk's end.
	first := transcriptLines(want[0])
	pad := (1 << 20) - len(first) - 10
	body := first + strings.Repeat("x", pad) + "\n" + transcriptLines(want[1], want[0])
	writeText(t, path, body)
	got, err := namedScratch(context.Background(), path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("named = %v, want %v", got, want)
	}
	chunks := 0
	if _, err := namedScratch(context.Background(), path, func() { chunks++ }); err != nil || chunks < 2 {
		t.Errorf("progress ran %d times over a file of two chunks, err %v: a long read must not look stalled", chunks, err)
	}
	writeText(t, path, `{"attachment":{"scratchpadDirectory":"/r/s/1\u002fscratchpad"}}`+"\n")
	if _, err := namedScratch(context.Background(), path, nil); err == nil {
		t.Error("an escaped scratch path was read as plain")
	}
}

// The whole path from the scan to the deletion, on fixture folders:
// autotrim's plan takes the ended sessions oldest first and stops once
// they hold what free space lacks; each folder is judged again right
// before rm deletes it, and every other folder stays.
func TestAgentScratchPruneEndToEnd(t *testing.T) {
	now := time.Now()
	root, real, home, config := numberedFixture(t, now)
	catalog, err := engine.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(catalog, func(r engine.Rule) bool { return r.ID == engine.RuleAgentScratch })
	rule := catalog[i]
	live := numberedLive(real, config)
	clock := func() time.Time { return now }
	// A delete that stopped midway, a crash say, left the oldest ended
	// session's folder aside.
	leftover := addLeftover(t, real, config, "100000000050", nidLeft, now.Add(-120*time.Hour), now.Add(-120*time.Hour))
	plan, survey, err := engine.PrunePlan(context.Background(), engine.Host{Home: home}, rule, engine.PruneRequest{
		Now: now, Free: 10_000_000, Target: 14_000_000, Volume: real,
		Items: func(ctx context.Context, _ engine.Rule) ([]engine.Item, error) {
			return (&agentSessions{Root: root, Live: live, Now: clock, w: testWalker()}).Ended(ctx)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var planned []string
	for _, a := range plan.Actions {
		planned = append(planned, filepath.Base(a.Path))
		if a.PreAction != engine.PreActionAgentScratchRecheck || a.Remove != engine.RemoveAgentScratch || !slices.Equal(a.Command, engine.ScratchCommand(a.Path)) {
			t.Errorf("action %+v: want the in-process delete under the recheck", a)
		}
	}
	if want := []string{filepath.Base(leftover), "100000000001", "100000000002"}; !slices.Equal(planned, want) {
		t.Fatalf("planned %v, want the three oldest ended sessions, one a delete's leftover, enough for 4 MB: %v (survey %+v)", planned, want, survey)
	}

	logPath := filepath.Join(t.TempDir(), "oplog.jsonl")
	log, err := oplog.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	recheck := &agentSessions{Live: live, Now: clock, w: testWalker()}
	exec := &executor.Executor{
		Log: log,
		PreActions: map[string]executor.PreAction{
			engine.PreActionAgentScratchRecheck: func(ctx context.Context, a engine.Action) (*trash.Receipt, error) {
				return nil, recheck.recheck(ctx, a.Path)
			},
		},
		Removers: map[string]executor.Remover{
			engine.RemoveAgentScratch: func(ctx context.Context, a engine.Action, checked time.Time) (engine.CacheUsage, error) {
				return recheck.remove(ctx, a.Path, checked)
			},
		},
	}
	// The second session is resumed between the plan and its delete.
	setAge(t, filepath.Join(config, "projects", projDir, nidEnded+".jsonl"), now)
	res, err := exec.Execute(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 2 || res.Failed != 1 || res.Pruned.Bytes < 3_500_000 || res.Pruned.Files < 3 {
		t.Errorf("result %+v: want the leftover and the oldest deleted and counted, the resumed one refused", res)
	}
	if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
		t.Errorf("the leftover is still there: %v", err)
	}
	if rest, _ := os.ReadDir(filepath.Join(real, doomedDir)); len(rest) != 0 {
		t.Errorf("the doomed folder still holds %v", rest)
	}
	entries, err := oplog.Read(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 6 || entries[0].Event != oplog.EventStart || entries[0].Kind != string(engine.ActionPrune) {
		t.Errorf("journal %+v: want a start line before each action", entries)
	}

	var left []string
	list, err := os.ReadDir(filepath.Join(real, numberedDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		left = append(left, e.Name())
	}
	want := []string{"100000000002", "100000000003", "100000000004", "100000000005", "100000000006", "100000000007", "100000000008", "100000000010", "100000000099", "other-tool"}
	if !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
}

// Free space at the target plans nothing; under it by little, only the
// oldest session goes.
func TestAgentScratchPruneStopsAtTheTarget(t *testing.T) {
	now := time.Now()
	root, real, home, config := numberedFixture(t, now)
	catalog, err := engine.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	rule := catalog[slices.IndexFunc(catalog, func(r engine.Rule) bool { return r.ID == engine.RuleAgentScratch })]
	items := func(ctx context.Context, _ engine.Rule) ([]engine.Item, error) {
		return (&agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}).Ended(ctx)
	}
	for _, tc := range []struct {
		free, target int64
		want         []string
	}{
		{20_000_000, 20_000_000, nil},
		{20_000_000, 20_000_001, []string{"100000000001"}},
		{0, engine.TrimToKeepUnder, []string{"100000000001", "100000000002", "100000000003"}},
	} {
		plan, _, err := engine.PrunePlan(context.Background(), engine.Host{Home: home}, rule, engine.PruneRequest{Now: now, Free: tc.free, Target: tc.target, Items: items})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range plan.Actions {
			got = append(got, filepath.Base(a.Path))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("free %d, target %d: planned %v, want %v", tc.free, tc.target, got, tc.want)
		}
	}
}

// Any process working in a scratch folder keeps it, not only a
// registered session; a working-folder listing that fails offers
// nothing.
func TestClaudeLivenessCountsEveryWorkingFolder(t *testing.T) {
	host := claudeHost{
		procs: func(context.Context) (map[int]process, error) { return map[int]process{}, nil },
		lines: func(context.Context, []int) (map[int]string, error) { return nil, nil },
		cwds: func(context.Context) ([]string, error) {
			return []string{"/tmp/claude-1000/s/100000000001/scratchpad/site", "relative"}, nil
		},
	}
	live, err := claudeLiveness(context.Background(), testWalker(), host)
	if err != nil {
		t.Fatal(err)
	}
	if !live.inside(scanSpelling("/tmp/claude-1000/s/100000000001")) || live.inside("/tmp/claude-1000/s/100000000002") {
		t.Errorf("paths %v: want the dev server's folder to keep its scratch, and only it", live.paths)
	}
	host.cwds = func(context.Context) ([]string, error) { return nil, errors.New("lsof failed") }
	if _, err := claudeLiveness(context.Background(), testWalker(), host); err == nil {
		t.Error("a failed working-folder listing must leave every session kept")
	}
}

// After the rename the processes are read again: a session that woke
// since the recheck began gets its folder back, at its own path, and
// nothing is deleted.
func TestRemoveAgentScratchPutsBackAWokenSession(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		wake func(live *liveness, real, doomed string)
	}{
		{"registered", func(l *liveness, _, _ string) { l.sessions[nidEnded] = true }},
		{"working inside", func(l *liveness, _, doomed string) { l.paths = append(l.paths, filepath.Join(doomed, "scratchpad")) }},
		{"claude --continue, not yet registered", func(l *liveness, _, _ string) { l.started = append(l.started, now) }},
	} {
		_, real, _, config := numberedFixture(t, now)
		folder := filepath.Join(real, numberedDir, "100000000002")
		reads := 0
		base := numberedLive(real, config)
		a := &agentSessions{
			Live: func(ctx context.Context) (liveness, error) {
				reads++
				live, err := base(ctx)
				if reads > 1 {
					entries, _ := os.ReadDir(filepath.Join(real, doomedDir))
					doomed := ""
					if len(entries) == 1 {
						doomed = filepath.Join(real, doomedDir, entries[0].Name())
					}
					tc.wake(&live, real, doomed)
				}
				return live, err
			},
			Now: func() time.Time { return now },
			w:   testWalker(),
		}
		u, err := a.remove(context.Background(), folder, now.Add(-time.Second))
		if err == nil || !strings.Contains(err.Error(), "kept now") || u.Files != 0 {
			t.Errorf("%s: remove = %+v, %v; want it kept", tc.name, u, err)
		}
		if _, err := os.Stat(filepath.Join(folder, "scratchpad", "out.bin")); err != nil {
			t.Errorf("%s: the folder is not back in place: %v", tc.name, err)
		}
		if rest, _ := os.ReadDir(filepath.Join(real, doomedDir)); len(rest) != 0 {
			t.Errorf("%s: the doomed folder still holds %v", tc.name, rest)
		}
	}
}

// An unregistered claude process that started before the recheck began
// is not a session waking up.
func TestRemoveAgentScratchIgnoresAnOlderUnregisteredProcess(t *testing.T) {
	now := time.Now()
	_, real, _, config := numberedFixture(t, now)
	base := numberedLive(real, config)
	a := &agentSessions{
		Live: func(ctx context.Context) (liveness, error) {
			live, err := base(ctx)
			live.started = []time.Time{now.Add(-time.Hour)}
			return live, err
		},
		Now: func() time.Time { return now },
		w:   testWalker(),
	}
	folder := filepath.Join(real, numberedDir, "100000000002")
	u, err := a.remove(context.Background(), folder, now)
	if err != nil || u.Files == 0 {
		t.Errorf("remove = %+v, %v; want the folder deleted", u, err)
	}
	if _, err := os.Lstat(folder); !os.IsNotExist(err) {
		t.Errorf("folder still there: %v", err)
	}
}

// removeTree along what a session's folder can hold: every row inside
// is deleted, nothing outside changes, its mode included, and a folder
// on another volume is left whole.
func TestRemoveTree(t *testing.T) {
	tmp := t.TempDir()
	out := filepath.Join(tmp, "out")
	doomed := filepath.Join(tmp, doomedDir)
	scratch := filepath.Join(doomed, "100000000001.00000000")
	mk := func(p string) {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chmod := func(p string, m os.FileMode) {
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
	}
	// Outside: a repository object a local clone hard-links, and a
	// read-only folder a link points at.
	writeFile(t, filepath.Join(out, "obj"), 100)
	chmod(filepath.Join(out, "obj"), 0o444)
	mk(filepath.Join(out, "ro"))
	writeFile(t, filepath.Join(out, "ro", "keep"), 100)
	chmod(filepath.Join(out, "ro"), 0o555)
	// Inside: a Go module cache (read-only folders), a folder its owner
	// may not even read, the clone's hard link, a link out, and a folder
	// the test reports as on another volume, a mount.
	writeFile(t, filepath.Join(scratch, "mod", "pkg@v1", "sub", "f.go"), 100)
	chmod(filepath.Join(scratch, "mod", "pkg@v1", "sub"), 0o555)
	chmod(filepath.Join(scratch, "mod", "pkg@v1"), 0o555)
	writeFile(t, filepath.Join(scratch, "locked", "deep", "f"), 100)
	chmod(filepath.Join(scratch, "locked"), 0)
	mk(filepath.Join(scratch, "clone"))
	if err := os.Link(filepath.Join(out, "obj"), filepath.Join(scratch, "clone", "obj")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(out, "ro"), filepath.Join(scratch, "link")); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(scratch, "mnt")
	writeFile(t, filepath.Join(mount, "remote.txt"), 100)
	onMount := func(path string, st *unix.Stat_t) uint64 {
		if path == mount {
			return uint64(st.Dev) + 1
		}
		return uint64(st.Dev)
	}

	u, err := removeTree(scratch, onMount)
	if err == nil || !strings.Contains(err.Error(), "another volume") {
		t.Errorf("err = %v, want the mount refused", err)
	}
	if _, err := os.Stat(filepath.Join(mount, "remote.txt")); err != nil {
		t.Errorf("the mount's file is gone: %v", err)
	}
	for _, p := range []string{"mod", "locked", "clone", "link"} {
		if _, err := os.Lstat(filepath.Join(scratch, p)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", p, err)
		}
	}
	if u.Files != 4 {
		t.Errorf("deleted %d files, want 4 (the mount's left)", u.Files)
	}
	for p, want := range map[string]os.FileMode{filepath.Join(out, "obj"): 0o444, filepath.Join(out, "ro"): 0o555, filepath.Join(out, "ro", "keep"): 0o644} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("%s outside the folder is gone: %v", p, err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %o, want %o: the delete changed a file outside its folder", p, got, want)
		}
	}

	// With the mount gone, the rest goes.
	if _, err := removeTree(scratch, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", scratch, err)
	}

	// A folder path that is itself a link: the link goes, not its target.
	linked := filepath.Join(doomed, "100000000002.00000000")
	if err := os.Symlink(out, linked); err != nil {
		t.Fatal(err)
	}
	if u, err := removeTree(linked, nil); err != nil || u.Files != 1 {
		t.Errorf("removeTree of a link = %+v, %v", u, err)
	}
	if _, err := os.Stat(filepath.Join(out, "obj")); err != nil {
		t.Errorf("the link's target lost its files: %v", err)
	}
}

// A folder holding a volume's mount point is kept, a delete's leftover
// included: the delete would stop at the mount on every run. A mount
// table that cannot be read keeps every folder.
func TestAgentSessionsKeepAFolderHoldingAMount(t *testing.T) {
	now := time.Now()
	root, real, _, config := numberedFixture(t, now)
	leftover := addLeftover(t, real, config, "100000000050", nidLeft, now.Add(-120*time.Hour), now.Add(-120*time.Hour))
	mounts := []string{
		"/",
		// Spelled as the mount table spells /tmp paths on macOS.
		filepath.Join(real, numberedDir, "100000000002", "scratchpad", "mnt"),
		filepath.Join(leftover, "mnt"),
		// A volume mounted on the folder itself.
		filepath.Join(real, numberedDir, "100000000003"),
	}
	var mountErr error
	a := func() *agentSessions {
		return &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker(),
			Mounts: func() ([]string, error) { return mounts, mountErr }}
	}
	ended, err := a().Ended(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range ended {
		got = append(got, filepath.Base(it.Path))
	}
	slices.Sort(got)
	if want := []string{"100000000001"}; !slices.Equal(got, want) {
		t.Errorf("ended %v, want %v", got, want)
	}
	kept, _ := a().Kept(context.Background())
	for _, it := range kept {
		switch filepath.Base(it.Path) {
		case "100000000002":
			if !strings.HasSuffix(it.Label, "holds a mounted volume at scratchpad/mnt; unmount it first") {
				t.Errorf("label %q", it.Label)
			}
		case filepath.Base(leftover):
			if !strings.HasSuffix(it.Label, "holds a mounted volume at mnt; unmount it first") {
				t.Errorf("leftover label %q", it.Label)
			}
		case "100000000003":
			if !strings.Contains(it.Label, "holds a mounted volume") {
				t.Errorf("label %q, want the folder a volume is mounted on kept", it.Label)
			}
		}
	}
	mountErr = errors.New("getfsstat failed")
	if ended, _ := a().Ended(context.Background()); len(ended) != 0 {
		t.Errorf("ended %d folders with the mount table unread, want none", len(ended))
	}
}

// A session resumed while the recheck walks its folder has registered
// before it writes anything; the recheck reads the processes again
// after its walk. A scan's Trash move has no other guard.
func TestRecheckSeesAResumeDuringItsWalk(t *testing.T) {
	now := time.Now()
	_, real, _, config := numberedFixture(t, now)
	reads := 0
	base := numberedLive(real, config)
	a := &agentSessions{
		Live: func(ctx context.Context) (liveness, error) {
			reads++
			live, err := base(ctx)
			if reads > 1 {
				live.sessions[nidEnded] = true
			}
			return live, err
		},
		Now: func() time.Time { return now },
		w:   testWalker(),
	}
	err := a.recheck(context.Background(), filepath.Join(real, numberedDir, "100000000002"))
	if err == nil || !strings.Contains(err.Error(), "running") {
		t.Errorf("recheck = %v after %d process reads, want the resumed session kept", err, reads)
	}
}

// A leftover's name gives back the path it was taken from, for both
// layouts; any other name gives none.
func TestLeftoverName(t *testing.T) {
	dir := filepath.Join("/r", doomedDir)
	for name, want := range map[string]agentSession{
		"s.100000000002.0badf00d":                {numbered: true, origin: "/r/s/100000000002"},
		"-Users-x-a.b." + nidEnded + ".0badf00d": {refs: []sessionRef{{"-Users-x-a.b", nidEnded}}, origin: "/r/-Users-x-a.b/" + nidEnded},
		"100000000002.0badf00d":                  {},
		"s.100000000002.0bad":                    {},
		"s.notanumber.0badf00d":                  {},
		".." + "." + nidEnded + ".0badf00d":      {},
		doomedDir + "." + nidEnded + ".0badf00d": {},
	} {
		got := leftover(filepath.Join(dir, name))
		if got.origin != want.origin || got.numbered != want.numbered || !slices.Equal(got.refs, want.refs) || !got.doomed {
			t.Errorf("leftover(%q) = %+v, want %+v", name, got, want)
		}
	}
}

// A leftover is judged as its session's: one whose session runs, was
// resumed or made its folder again is kept, and so is one whose name
// does not say whose it was. A crash between the rename and the second
// process read leaves such a folder unchecked.
func TestAgentSessionsJudgeALeftoverAsItsSession(t *testing.T) {
	now := time.Now()
	old := now.Add(-120 * time.Hour)
	for _, tc := range []struct {
		name, want string
		setup      func(t *testing.T, real, config string, live *liveness)
	}{
		{"ended", "", nil},
		{"running", "running", func(_ *testing.T, _, _ string, l *liveness) { l.sessions[nidLeft] = true }},
		{"working in its old path", "a running process works inside it", func(_ *testing.T, real, _ string, l *liveness) {
			l.paths = append(l.paths, filepath.Join(real, numberedDir, "100000000050", "scratchpad"))
		}},
		{"resumed", "transcript changed within 24h", func(t *testing.T, _, config string, _ *liveness) {
			setAge(t, filepath.Join(config, "projects", projDir, nidLeft+".jsonl"), now)
		}},
		{"folder made again", "made 100000000050 again", func(t *testing.T, real, _ string, _ *liveness) {
			writeFile(t, filepath.Join(real, numberedDir, "100000000050", "scratchpad", "new.txt"), 10)
			ageTree(t, filepath.Join(real, numberedDir, "100000000050"), old)
		}},
	} {
		root, real, _, config := numberedFixture(t, now)
		left := addLeftover(t, real, config, "100000000050", nidLeft, old, old)
		base := numberedLive(real, config)
		live := func(ctx context.Context) (liveness, error) {
			l, err := base(ctx)
			if tc.setup != nil {
				tc.setup(t, real, config, &l)
			}
			return l, err
		}
		a := &agentSessions{Root: root, Live: live, Now: func() time.Time { return now }, w: testWalker()}
		ended, _ := a.Ended(context.Background())
		offered := slices.ContainsFunc(ended, func(it engine.Item) bool { return it.Path == left })
		recheck := (&agentSessions{Live: live, Now: func() time.Time { return now }, w: testWalker()}).recheck(context.Background(), left)
		if tc.want == "" {
			if !offered || recheck != nil {
				t.Errorf("%s: offered %v, recheck %v; want the leftover deleted", tc.name, offered, recheck)
			}
			continue
		}
		if offered || recheck == nil || !strings.Contains(recheck.Error(), tc.want) {
			t.Errorf("%s: offered %v, recheck %v; want it kept: %s", tc.name, offered, recheck, tc.want)
		}
	}

	root, real, _, config := numberedFixture(t, now)
	odd := filepath.Join(real, doomedDir, "100000000050.0badf00d")
	writeFile(t, filepath.Join(odd, "x"), 100)
	ageTree(t, odd, old)
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	ended, _ := a.Ended(context.Background())
	if slices.ContainsFunc(ended, func(it engine.Item) bool { return it.Path == odd }) {
		t.Error("a leftover whose name does not say whose it was is offered")
	}
}

// When the woken session has made its folder again, the leftover cannot
// go back; the scan then keeps it while the session runs.
func TestRemoveAgentScratchFailedPutBackStaysItsSessions(t *testing.T) {
	now := time.Now()
	root, real, _, config := numberedFixture(t, now)
	folder := filepath.Join(real, numberedDir, "100000000002")
	reads := 0
	base := numberedLive(real, config)
	live := func(ctx context.Context) (liveness, error) {
		reads++
		l, err := base(ctx)
		if reads > 1 {
			writeFile(t, filepath.Join(folder, "scratchpad", "new.txt"), 10)
			l.sessions[nidEnded] = true
		}
		return l, err
	}
	a := &agentSessions{Live: live, Now: func() time.Time { return now }, w: testWalker()}
	if _, err := a.remove(context.Background(), folder, now.Add(-time.Second)); err == nil || !strings.Contains(err.Error(), "could not be put back") {
		t.Fatalf("remove = %v, want the put-back to fail", err)
	}
	scan := &agentSessions{Root: root, Live: live, Now: func() time.Time { return now }, w: testWalker()}
	ended, _ := scan.Ended(context.Background())
	for _, it := range ended {
		if strings.Contains(it.Path, doomedDir) {
			t.Errorf("offered %s while its session runs", it.Path)
		}
	}
}

// A leftover the delete cannot finish (a locked file) is kept a day
// before a prune tries it again, not planned on every tick.
func TestRemoveAgentScratchFailedDeleteWaitsADay(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("file flags are set on macOS only")
	}
	now := time.Now()
	old := now.Add(-120 * time.Hour)
	root, real, _, config := numberedFixture(t, now)
	left := addLeftover(t, real, config, "100000000050", nidLeft, old, old)
	locked := filepath.Join(left, "scratchpad", "out.bin")
	if err := unix.Chflags(locked, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Chflags(locked, 0) })
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	if _, err := a.remove(context.Background(), left, now); err == nil {
		t.Fatal("the delete of a locked file passed")
	}
	ended, _ := a.Ended(context.Background())
	if slices.ContainsFunc(ended, func(it engine.Item) bool { return it.Path == left }) {
		t.Error("a leftover whose delete just failed is offered again")
	}
	later := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now.Add(25 * time.Hour) }, w: testWalker()}
	if ended, _ := later.Ended(context.Background()); !slices.ContainsFunc(ended, func(it engine.Item) bool { return it.Path == left }) {
		t.Error("a day later the leftover is not offered again")
	}
}

// A leftover can hold a git worktree made in it just before it was
// taken aside; it is kept, as a session's folder is.
func TestAgentSessionsKeepALeftoverHoldingAWorktree(t *testing.T) {
	now := time.Now()
	old := now.Add(-120 * time.Hour)
	root, real, _, config := numberedFixture(t, now)
	left := addLeftover(t, real, config, "100000000050", nidLeft, old, old)
	repo := filepath.Join(filepath.Dir(filepath.Dir(real)), "repo", ".git", "worktrees", "wt")
	if _, err := os.Stat(repo); err != nil {
		t.Fatal(err)
	}
	writeText(t, filepath.Join(left, "scratchpad", "wt", ".git"), "gitdir: "+repo+"\n")
	ageTree(t, left, old)
	a := &agentSessions{Root: root, Live: numberedLive(real, config), Now: func() time.Time { return now }, w: testWalker()}
	ended, err := a.Ended(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(ended, func(it engine.Item) bool { return it.Path == left }) {
		t.Error("a leftover holding a worktree is offered")
	}
	if err := a.recheck(context.Background(), left); err == nil || !strings.Contains(err.Error(), "holds git worktree scratchpad/wt") {
		t.Errorf("recheck = %v, want the worktree to keep the leftover", err)
	}
}
