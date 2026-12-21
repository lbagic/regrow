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
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lbagic/regrow/internal/engine"
)

// doomedDir holds, under the scratch root, the folders a prune has
// taken from their sessions and is deleting, each named
// <parent>.<name>.<random> after the path it was taken from. Only
// regrow writes it; a folder left there by a delete that did not
// finish is judged again as its session's, by that name.
const doomedDir = ".regrow-doomed"

// leftover is the session folder a delete left in doomedDir at path:
// its origin, and its refs for an old-layout one, parsed from its
// name. origin is "" for a name regrow does not give.
func leftover(path string) agentSession {
	s := agentSession{path: path, doomed: true}
	rest, rnd, ok := cutLast(filepath.Base(path), '.')
	if !ok || len(rnd) != 8 {
		return s
	}
	parent, base, ok := cutLast(rest, '.')
	if !ok || parent == "" || parent == "." || parent == ".." || parent == doomedDir {
		return s
	}
	switch {
	case sessionIDRe.MatchString(base):
		s.refs = []sessionRef{{parent, base}}
	case parent == numberedDir && scratchNumRe.MatchString(base):
		s.numbered = true
	default:
		return s
	}
	s.origin = filepath.Join(filepath.Dir(filepath.Dir(path)), parent, base)
	return s
}

func cutLast(s string, sep byte) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

// RemoveAgentScratch is agent-scratch's in-process delete: it takes the
// folder from its session's path in one rename, reads the processes
// again, puts the folder back when a session has woken since checked
// (the time the executor began its recheck), and otherwise deletes it
// by removeTree. It returns what it deleted, failed or not.
func RemoveAgentScratch(ctx context.Context, path string, checked time.Time) (engine.CacheUsage, error) {
	return (&agentSessions{}).remove(ctx, path, checked)
}

func (a *agentSessions) remove(ctx context.Context, path string, checked time.Time) (engine.CacheUsage, error) {
	if filepath.Base(filepath.Dir(path)) == doomedDir {
		return a.removeAside(path)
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
		return a.removeAside(doomed)
	}
	kept := fmt.Errorf("%s is kept now: %s", filepath.Base(path), reason)
	if err := os.Rename(doomed, path); err != nil {
		// The scan judges it as its session's from now on.
		return engine.CacheUsage{}, errors.Join(kept, fmt.Errorf("it could not be put back, and waits in %s: %w", doomed, err))
	}
	return engine.CacheUsage{}, kept
}

// removeAside deletes a folder in doomedDir. One that fails is marked
// changed now, so the scan keeps it a day, as it keeps any scratch
// changed within the window, before a prune tries it again.
func (a *agentSessions) removeAside(doomed string) (engine.CacheUsage, error) {
	u, err := removeTree(doomed, nil)
	if err != nil {
		now := unix.NsecToTimespec(a.now().UnixNano())
		_ = unix.UtimesNanoAt(unix.AT_FDCWD, doomed, []unix.Timespec{now, now}, unix.AT_SYMLINK_NOFOLLOW)
	}
	return u, err
}

// takeAside renames the folder into the doomed folder beside its
// session folders, on the same volume: its session's path is gone in
// one step, however large the folder. The new name keeps the old path
// (leftover).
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
	doomed := filepath.Join(dir, filepath.Base(filepath.Dir(path))+"."+filepath.Base(path)+"."+hex.EncodeToString(b))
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
		if err := unix.Unlinkat(dirfd, name, 0); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return nil
			}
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
	fd, err := t.openDir(dirfd, name, path, &st)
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
// handle of its own until then; only when the name is still the folder
// seen (a folder cannot be hard-linked, so no file outside shares it).
func (t *treeRemover) openDir(dirfd int, name, path string, seen *unix.Stat_t) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(dirfd, name, flags, 0)
	if errors.Is(err, unix.EACCES) {
		var now unix.Stat_t
		if serr := unix.Fstatat(dirfd, name, &now, unix.AT_SYMLINK_NOFOLLOW); serr != nil || now.Mode&unix.S_IFMT != unix.S_IFDIR || now.Ino != seen.Ino || now.Dev != seen.Dev {
			return -1, fmt.Errorf("%s changed while it was being deleted, so it is left", path)
		}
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
