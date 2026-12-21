//go:build darwin

package scanner

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lbagic/regrow/internal/engine"
)

// A leftover the delete cannot finish (a locked file) is kept a day
// before a prune tries it again, not planned on every tick.
func TestRemoveAgentScratchFailedDeleteWaitsADay(t *testing.T) {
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
