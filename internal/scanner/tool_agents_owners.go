package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lbagic/regrow/internal/engine"
)

// scratchKey opens the attachment field in which a transcript names its
// session's scratch folder, <root>/s/<number>/scratchpad. Inside a
// message's text the quotes are escaped, so only the field matches.
const scratchKey = `"scratchpadDirectory":"`

// ownersMargin reaches back before the oldest folder's birth: a session
// may name its folder in its transcript a moment before it makes it.
const ownersMargin = time.Hour

// maxScratchValue bounds the path read after scratchKey.
const maxScratchValue = 4096

// scratchOwners maps each numbered folder to the sessions whose
// transcripts name it. complete is false when a transcript that could
// name one of them could not be read, nor every config folder found.
type scratchOwners struct {
	names    map[string][]sessionRef
	complete bool
}

// owners reads the transcripts of every config folder Live found, top
// level only (<config>/projects/<project>/<id>.jsonl; a subagent runs
// in its session's process and shares its scratch), and maps the
// folders under numbered to the sessions that name them. A transcript
// last written before the oldest folder was made cannot name it, so
// only newer ones are read; a folder whose birth cannot be read makes
// every transcript count.
func (a *agentSessions) owners(ctx context.Context, live liveness, numbered string, folders []string) scratchOwners {
	w := a.walker()
	out := scratchOwners{names: map[string][]sessionRef{}, complete: !live.configsPartial && len(live.configs) > 0}
	var since time.Time
	for i, f := range folders {
		fi, err := w.lstat(ctx, f)
		if err != nil {
			since = time.Time{}
			break
		}
		b, ok := birthTime(fi)
		if !ok {
			since = time.Time{}
			break
		}
		if i == 0 || b.Before(since) {
			since = b
		}
	}
	if !since.IsZero() {
		since = since.Add(-ownersMargin)
	}
	wanted := map[string]bool{}
	for _, f := range folders {
		wanted[f] = true
	}
	for _, config := range live.configs {
		projects := filepath.Join(config, "projects")
		dirs, partial, err := w.list(ctx, projects)
		if err != nil {
			if !absent(err) {
				out.complete = false
			}
			continue
		}
		out.complete = out.complete && !partial
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			dir := filepath.Join(projects, d.Name())
			files, partial, err := w.list(ctx, dir)
			if err != nil || partial {
				out.complete = false
				if err != nil {
					continue
				}
			}
			for _, f := range files {
				id, ok := strings.CutSuffix(f.Name(), ".jsonl")
				if !ok || !sessionIDRe.MatchString(id) || !f.Type().IsRegular() {
					continue
				}
				path := filepath.Join(dir, f.Name())
				fi, err := w.lstat(ctx, path)
				if err != nil {
					out.complete = out.complete && absent(err)
					continue
				}
				if !since.IsZero() && fi.ModTime().Before(since) {
					continue
				}
				named, err := bounded(ctx, w, path, func() ([]string, error) { return namedScratch(ctx, path, w.progressed) })
				if err != nil {
					if ctx.Err() != nil {
						return out
					}
					out.complete = out.complete && absent(err)
					continue
				}
				ref := sessionRef{d.Name(), id}
				for _, n := range named {
					folder, ok := numberedFolder(numbered, n)
					if ok && wanted[folder] && !containsRef(out.names[folder], ref) {
						out.names[folder] = append(out.names[folder], ref)
					}
				}
			}
		}
	}
	return out
}

func containsRef(refs []sessionRef, r sessionRef) bool {
	for _, x := range refs {
		if x == r {
			return true
		}
	}
	return false
}

// numberedFolder is the numbered folder a named scratch path lies in.
func numberedFolder(numbered, named string) (string, bool) {
	rest, ok := strings.CutPrefix(scanSpelling(named), numbered+string(filepath.Separator))
	if !ok {
		return "", false
	}
	n, _, _ := strings.Cut(rest, string(filepath.Separator))
	if !scratchNumRe.MatchString(n) {
		return "", false
	}
	return filepath.Join(numbered, n), true
}

// errEscapedScratch: a named path holds a JSON escape, which this
// reader does not decode, so the folder it names cannot be told.
var errEscapedScratch = errors.New("a scratch path in the transcript is escaped")

// namedScratch streams a transcript and returns every distinct path its
// scratchKey fields name. Transcripts run to hundreds of megabytes with
// lines of megabytes, so it reads in chunks rather than lines. progress
// runs after each chunk: a long read is not a stalled one.
func namedScratch(ctx context.Context, path string, progress func()) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	key := []byte(scratchKey)
	chunk := make([]byte, 1<<20)
	var carry []byte
	seen := map[string]bool{}
	var out []string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := f.Read(chunk)
		if progress != nil {
			progress()
		}
		data := append(carry, chunk[:n]...)
		carry = nil
		eof := errors.Is(rerr, io.EOF)
		for {
			i := bytes.Index(data, key)
			if i < 0 {
				// A key cut by the chunk's end starts within its last bytes.
				if keep := len(key) - 1; len(data) > keep {
					data = data[len(data)-keep:]
				}
				carry = append(carry[:0], data...)
				break
			}
			rest := data[i+len(key):]
			end := bytes.IndexByte(rest, '"')
			if end < 0 {
				if len(rest) <= maxScratchValue && !eof {
					carry = append([]byte(nil), data[i:]...)
				}
				break
			}
			if end > 0 && end <= maxScratchValue {
				v := rest[:end]
				if bytes.IndexByte(v, '\\') >= 0 {
					return nil, errEscapedScratch
				}
				if s := string(v); !seen[s] {
					seen[s] = true
					out = append(out, s)
				}
			}
			data = rest[end+1:]
		}
		if eof {
			return out, nil
		}
		if rerr != nil {
			return nil, rerr
		}
	}
}

// MeasureAgentScratch counts the files and bytes in a session's scratch
// folder: what agent-scratch's prune deletes. A folder that is gone
// counts zero.
func MeasureAgentScratch(ctx context.Context, path string) (engine.CacheUsage, error) {
	var mu sync.Mutex
	closed := false
	var files int
	u, found, err := defaultWalker.usageSeeing(ctx, path, func(_ string, e fs.DirEntry) {
		if e.IsDir() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !closed {
			files++
		}
	})
	mu.Lock()
	closed = true
	mu.Unlock()
	if err != nil {
		return engine.CacheUsage{}, err
	}
	if !found {
		return engine.CacheUsage{}, nil
	}
	if u.Partial {
		return engine.CacheUsage{}, fmt.Errorf("%s could not be read in full", path)
	}
	return engine.CacheUsage{Files: files, Bytes: u.Bytes}, nil
}
