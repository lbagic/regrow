package autopilot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lbagic/regrow/internal/engine"
	"github.com/lbagic/regrow/internal/executor"
	"github.com/lbagic/regrow/internal/oplog"
	"github.com/lbagic/regrow/internal/trash"
)

// scratchHarness adds agent-scratch to the harness, ahead of the Go
// build cache as the catalog sorts it: three ended sessions' folders,
// the scan that offers them, a recheck that refuses the folders in
// refuse, and rm limited to the fixture's folders.
type scratchHarness struct {
	*harness
	root    string
	folders map[string]time.Duration // folder name → age at start
	refuse  map[string]bool
	queries int
}

func newScratchHarness(t *testing.T) *scratchHarness {
	h := &scratchHarness{harness: newHarness(t), refuse: map[string]bool{}}
	h.root = filepath.Join(h.ap.Volume, "tmp", "claude-1000", "s")
	h.folders = map[string]time.Duration{"100000000001": 96 * time.Hour, "100000000002": 72 * time.Hour, "100000000003": 30 * time.Hour}
	for name := range h.folders {
		p := filepath.Join(h.root, name, "scratchpad", "out.bin")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rule := engine.Rule{
		ID: engine.RuleAgentScratch, Title: "Agent session scratch (ended sessions)", Category: "dev-caches", Risk: engine.RiskCaution,
		ToolQuery: engine.RuleAgentScratch, PreAction: engine.PreActionAgentScratchRecheck,
		Prune: &engine.Prune{MinAge: engine.Duration(engine.AgentScratchWindow)},
	}
	h.ap.Catalog = append([]engine.Rule{rule}, h.ap.Catalog...)
	h.ap.Query = func(ctx context.Context, r engine.Rule) ([]engine.Item, error) {
		h.queries++
		var out []engine.Item
		for name, age := range h.folders {
			p := filepath.Join(h.root, name)
			u, err := h.measure(p)
			if err != nil || u.Files == 0 {
				continue
			}
			out = append(out, engine.Item{Path: p, Bytes: u.Bytes, LastUsed: start.Add(-age)})
		}
		return out, nil
	}
	h.ap.PreActions = map[string]executor.PreAction{
		engine.PreActionAgentScratchRecheck: func(_ context.Context, a engine.Action) (*trash.Receipt, error) {
			if h.refuse[filepath.Base(a.Path)] {
				return nil, errors.New("session is kept now: running")
			}
			return nil, nil
		},
	}
	h.ap.Measures = map[string]executor.Measure{
		engine.MeasureAgentScratch: func(_ context.Context, a engine.Action) (engine.CacheUsage, error) { return h.measure(a.Path) },
	}
	goRun := h.ap.RunNative
	h.ap.RunNative = func(ctx context.Context, argv []string) error {
		if len(argv) == 5 && slices.Equal(argv[:4], engine.ScratchCommand("")[:4]) && strings.HasPrefix(argv[4], h.root+"/") {
			h.ran = append(h.ran, argv)
			return exec.Command(argv[0], argv[1:]...).Run()
		}
		return goRun(ctx, argv)
	}
	return h
}

func (h *scratchHarness) measure(path string) (engine.CacheUsage, error) {
	var u engine.CacheUsage
	err := filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipAll
			}
			return err
		}
		if !d.IsDir() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			u.Files++
			u.Bytes += fi.Size()
		}
		return nil
	})
	return u, err
}

func (h *scratchHarness) left() []string {
	var out []string
	for name := range h.folders {
		if _, err := os.Lstat(filepath.Join(h.root, name)); err == nil {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func (h *scratchHarness) openGateFor(id string) {
	h.t.Helper()
	log, err := oplog.Open(h.ap.OplogPath)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range []oplog.Entry{
		{Run: "manual-" + id, Seq: 1, Event: oplog.EventStart, RuleID: id, Kind: "prune"},
		{Run: "manual-" + id, Seq: 1, Event: oplog.EventDone, RuleID: id, Pruned: &oplog.Pruned{}},
	} {
		if err := log.Append(e); err != nil {
			h.t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		h.t.Fatal(err)
	}
}

func TestAutotrimPrunesScratchOldestFirstToTheTarget(t *testing.T) {
	h := newScratchHarness(t)
	h.openGateFor(engine.RuleAgentScratch)
	h.openGate()
	// A folder and a half short of the 50 GiB band.
	h.free = 50*gib - 3<<19

	tick, err := h.ap.Tick(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if tick.Pruned == nil || tick.Pruned.RuleID != engine.RuleAgentScratch || tick.Pruned.Files != 2 || tick.Pruned.Bytes != 2<<20 {
		t.Fatalf("pruned = %+v, want the two oldest sessions' folders", tick.Pruned)
	}
	if got, want := h.left(), []string{"100000000003"}; !slices.Equal(got, want) {
		t.Errorf("folders left = %v, want %v", got, want)
	}
	if !slices.Equal(h.entries(), allEntries) {
		t.Errorf("one prune a tick: the Go cache lost %v", h.entries())
	}
	var starts []string
	for _, e := range h.journal() {
		if e.Event == oplog.EventStart && e.Run == tick.Pruned.Run {
			starts = append(starts, filepath.Base(e.Path))
		}
	}
	if want := []string{"100000000001", "100000000002"}; !slices.Equal(starts, want) {
		t.Errorf("journaled %v, want a start line for each folder, oldest first: %v", starts, want)
	}
}

func TestAutotrimFallsToTheGoCacheWhenNoScratchHasEnded(t *testing.T) {
	h := newScratchHarness(t)
	h.folders = map[string]time.Duration{}
	h.openGateFor(engine.RuleAgentScratch)
	h.openGate()
	h.free = 50*gib - h.size/2

	tick, err := h.ap.Tick(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if tick.Pruned == nil || tick.Pruned.RuleID != engine.RuleGoBuildCache || tick.Pruned.Files != 1 || h.queries != 1 {
		t.Fatalf("pruned = %+v after %d scans, want the Go cache's oldest entry", tick.Pruned, h.queries)
	}
}

func TestAutotrimLockedScratchLeavesTheGoCacheItsTurn(t *testing.T) {
	h := newScratchHarness(t)
	h.openGate()

	h.free = 80 * gib
	tick, err := h.ap.Tick(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if tick.Pruned != nil {
		t.Errorf("with headroom to spare and one gate open, the tick names no other: %+v", tick.Pruned)
	}

	h.free = 50*gib - h.size/2
	tick, err = h.ap.Tick(context.Background(), true)
	if err != nil {
		t.Fatalf("a locked rule beside an open one must not fail the tick: %v", err)
	}
	if tick.Pruned == nil || tick.Pruned.RuleID != engine.RuleGoBuildCache || h.queries != 0 {
		t.Fatalf("pruned = %+v, scans %d: want the Go cache pruned and scratch left unscanned", tick.Pruned, h.queries)
	}
	if !slices.Equal(h.left(), []string{"100000000001", "100000000002", "100000000003"}) {
		t.Errorf("a locked rule deleted %v", h.left())
	}
}

func TestAutotrimEveryGateLockedFailsTheLowTick(t *testing.T) {
	h := newScratchHarness(t)
	h.free = 80 * gib
	tick, err := h.ap.Tick(context.Background(), true)
	if err != nil || tick.Pruned == nil || !strings.Contains(tick.Pruned.Skipped, "regrow prune agent-scratch --yes") {
		t.Errorf("with headroom to spare and every gate shut, the tick names the first: %+v, %v", tick.Pruned, err)
	}
	h.free = 40 * gib
	_, err = h.ap.Tick(context.Background(), true)
	if !errors.Is(err, ErrAutotrimLocked) || len(h.ran) != 0 {
		t.Errorf("err = %v, ran %v: want ErrAutotrimLocked and nothing run", err, h.ran)
	}
}

func TestAutotrimRecheckKeepsAResumedSession(t *testing.T) {
	h := newScratchHarness(t)
	h.openGateFor(engine.RuleAgentScratch)
	h.free = 50*gib - 3<<19
	h.refuse["100000000001"] = true

	tick, err := h.ap.Tick(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "kept now") {
		t.Errorf("err = %v, want the refused folder as the tick's failure", err)
	}
	if tick.Pruned == nil || tick.Pruned.Files != 1 {
		t.Fatalf("pruned = %+v, want the second folder deleted", tick.Pruned)
	}
	if got, want := h.left(), []string{"100000000001", "100000000003"}; !slices.Equal(got, want) {
		t.Errorf("folders left = %v, want %v", got, want)
	}
}

func TestAutotrimSaysWhyEveryRuleSkipped(t *testing.T) {
	h := newScratchHarness(t)
	h.folders = map[string]time.Duration{}
	h.openGateFor(engine.RuleAgentScratch)
	h.openGate()
	h.free = 50*gib - h.size/2
	h.now = start.Add(-100 * time.Hour) // no Go entry is past min_age yet

	tick, err := h.ap.Tick(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if tick.Pruned == nil || !strings.Contains(tick.Pruned.Skipped, "agent-scratch: no session has ended") || !strings.Contains(tick.Pruned.Skipped, "; go-build-cache: ") {
		t.Errorf("skipped = %+v, want each rule's reason", tick.Pruned)
	}
}

func TestPreviewOfScratchDeletesNothing(t *testing.T) {
	h := newScratchHarness(t)
	p, err := h.ap.Preview(context.Background(), h.ap.Catalog[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Plan.Actions) != 3 || len(p.Survey.Folders) != 3 || p.Survey.Folders[0].Path != filepath.Join(h.root, "100000000001") {
		t.Errorf("preview = %+v, want every ended session, oldest first", p.Survey)
	}
	if len(h.ran) != 0 || len(h.left()) != 3 || len(h.journal()) != 0 {
		t.Errorf("preview ran %v, left %v", h.ran, h.left())
	}
}
