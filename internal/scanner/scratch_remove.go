package scanner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lbagic/regrow/internal/engine"
)

// doomedDir holds, under the scratch root, the folders a prune has
// taken from their sessions and is deleting. Only regrow writes it; a
// folder left there by a delete that did not finish is offered first,
// and deleted with no further check.
const doomedDir = ".regrow-doomed"

// RemoveAgentScratch is agent-scratch's in-process delete: it takes the
// folder from its session's path in one rename, reads the processes
// again, puts the folder back when a session has woken since checked
// (the time the executor began its recheck), and otherwise deletes it
// by removeTree. It returns what it deleted, failed or not.
func RemoveAgentScratch(ctx context.Context, path string, checked time.Time) (engine.CacheUsage, error) {
	return (&agentSessions{}).remove(ctx, path, checked)
}

func (a *agentSessions) remove(ctx context.Context, path string, checked time.Time) (engine.CacheUsage, error) {
	parent := filepath.Dir(path)
	if filepath.Base(parent) == doomedDir {
		return removeTree(path, nil)
	}
	live, err := a.live(ctx)
	if err != nil {
		return engine.CacheUsage{}, fmt.Errorf("cannot tell whether the session of %s is running: %w", filepath.Base(path), err)
	}
	s, _, err := a.sessionAt(ctx, path, live)
	if err != nil {
		return engine.CacheUsage{}, err
	}
	doomed, err := takeAside(path)
	if err != nil {
		return engine.CacheUsage{}, err
	}
	reason := ""
	live, err = a.live(ctx)
	switch {
	case err != nil:
		reason = "cannot tell whether it is running: " + err.Error()
	case slices.ContainsFunc(s.refs, func(r sessionRef) bool { return live.sessions[r.id] }):
		reason = "running"
	case live.inside(path) || live.inside(doomed):
		reason = "a running process works inside it"
	case live.startedSince(checked):
		reason = "a claude process that registers nowhere started since the recheck, and may be resuming it"
	}
	if reason == "" {
		return removeTree(doomed, nil)
	}
	kept := fmt.Errorf("%s is kept now: %s", filepath.Base(path), reason)
	if err := os.Rename(doomed, path); err != nil {
		return engine.CacheUsage{}, errors.Join(kept, fmt.Errorf("it could not be put back, and waits in %s: %w", doomed, err))
	}
	return engine.CacheUsage{}, kept
}

// takeAside renames the folder into the doomed folder beside its
// session folders, on the same volume: its session's path is gone in
// one step, however large the folder.
func takeAside(path string) (string, error) {
	root := filepath.Dir(filepath.Dir(path))
	dir := filepath.Join(root, doomedDir)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a folder", dir)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	doomed := filepath.Join(dir, filepath.Base(path)+"."+hex.EncodeToString(b))
	if err := os.Rename(path, doomed); err != nil {
		return "", err
	}
	return doomed, nil
}

// removeTree deletes path and everything under it through directory
// handles: it follows no symlink (a link is unlinked as it is, path
// itself included), enters no folder on another device than path's
// parent (a mount inside the folder is refused and left, with its
// mount point), and makes a folder it must empty writable through that
// folder's own handle, never a file, which may be a hard link of one
// outside. Bytes count the blocks a file frees: none for a file with
// another link. devOf reads a stat's device; nil reads st.Dev.
func removeTree(path string, devOf func(path string, st *unix.Stat_t) uint64) (engine.CacheUsage, error) {
	if devOf == nil {
		devOf = func(_ string, st *unix.Stat_t) uint64 { return uint64(st.Dev) }
	}
	parent := filepath.Dir(path)
	pfd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return engine.CacheUsage{}, fmt.Errorf("open %s: %w", parent, err)
	}
	defer func() { _ = unix.Close(pfd) }()
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return engine.CacheUsage{}, fmt.Errorf("stat %s: %w", parent, err)
	}
	t := treeRemover{dev: devOf(parent, &st), devOf: devOf}
	err = t.removeAt(pfd, parent, filepath.Base(path))
	return t.done, err
}

type treeRemover struct {
	dev   uint64
	devOf func(path string, st *unix.Stat_t) uint64
	done  engine.CacheUsage
}

func (t *treeRemover) removeAt(dirfd int, dir, name string) error {
	path := filepath.Join(dir, name)
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := unix.Unlinkat(dirfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("delete %s: %w", path, err)
		}
		t.done.Files++
		if st.Nlink <= 1 {
			t.done.Bytes += st.Blocks * 512
		}
		return nil
	}
	if t.devOf(path, &st) != t.dev {
		return fmt.Errorf("%s is on another volume (a mount), so it is left as it is", path)
	}
	fd, err := t.openDir(dirfd, name, path)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	// The handle must be the folder stat saw: one swapped in since
	// (a link, another folder) is not entered.
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if opened.Ino != st.Ino || opened.Dev != st.Dev {
		return fmt.Errorf("%s changed while it was being deleted, so it is left", path)
	}
	if opened.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(opened.Mode&0o7777|0o700)); err != nil {
			return fmt.Errorf("open %s to delete it: %w", path, err)
		}
	}
	names, err := f.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("list %s: %w", path, err)
	}
	var errs []error
	for _, n := range names {
		if err := t.removeAt(fd, path, n); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if err := unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("delete %s: %w", path, err)
	}
	return nil
}

// openDir opens a folder by name, following no link. A folder its
// owner may not read is opened to its owner first, by name relative to
// its parent's handle and without following a link, since it has no
// handle of its own until then.
func (t *treeRemover) openDir(dirfd int, name, path string) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(dirfd, name, flags, 0)
	if errors.Is(err, unix.EACCES) {
		if cerr := unix.Fchmodat(dirfd, name, 0o700, unix.AT_SYMLINK_NOFOLLOW); cerr != nil {
			return -1, fmt.Errorf("open %s to delete it: %w", path, cerr)
		}
		fd, err = unix.Openat(dirfd, name, flags, 0)
	}
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", path, err)
	}
	return fd, nil
}
