package adoption

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Git is the git and signet2 adapters' shared reading (08-adopting-
// foundlings.md, First adapters). A source with a configured local root is
// read in place; otherwise its locator is fetched into a repository the
// server creates under Stage, which is removed after the run. Either way
// only blob objects are read, by hash, from the commit's tree: no
// checkout, so no filter, hook or attribute runs, and symlinks and
// submodules are entries counted, never paths opened.
type Git struct {
	Stage string // a directory in the signet's local directory
	Log   func(format string, args ...any)
}

// treeEntry is one regular-file entry of a tree.
type treeEntry struct {
	name, object string
	size         int
}

// lfsPointer starts a Git LFS pointer file.
const lfsPointer = "version https://git-lfs.github.com/spec/"

// repository opens the source's repository: its configured local root
// (a work tree's .git, or a bare repository), or a new stage the commit
// (or branch head) is fetched into. done removes the stage.
func (g Git) repository(ctx context.Context, p Pull, ref string, bySHA bool) (call gitCall, commit string, done func(), err error) {
	done = func() {}
	if err := checkGitVersion(ctx); err != nil {
		g.logf("adoption source %s: %v", p.Source.ID, err)
		return call, "", done, err
	}
	algorithm := "sha1"
	if bySHA && len(ref) == 64 || !bySHA && p.Source.PinAlgorithm == "git-sha256" {
		algorithm = "sha256"
	}
	if root := p.Local.Root; root != "" {
		// A work tree's .git directory, or a bare repository. A .git that is
		// a symlink or a file (a gitdir pointer) is refused, as 2.x refused
		// it: the root's owner could point it at another repository.
		gitDir := root
		st, err := os.Lstat(filepath.Join(root, ".git"))
		switch {
		case err == nil && st.IsDir():
			gitDir = filepath.Join(root, ".git")
		case err == nil:
			return call, "", done, fmt.Errorf("%w: the configured root's .git isn't a directory", ErrChanged)
		}
		// Alternates would let the root read objects from another
		// repository it names; refused, unlike 2.x.
		if _, err := os.Lstat(filepath.Join(gitDir, "objects", "info", "alternates")); err == nil {
			return call, "", done, fmt.Errorf("%w: the configured root borrows objects through alternates", ErrChanged)
		}
		call = gitCall{gitDir: gitDir}
		target := ref + "^{commit}"
		if !bySHA {
			target = "refs/heads/" + ref + "^{commit}"
		}
		out, stderr, err := call.run(ctx, "", "rev-parse", "--verify", "--end-of-options", target)
		if err != nil {
			g.logf("git rev-parse in the configured root: %v: %s", err, logText(stderr))
			return call, "", done, fmt.Errorf("%w: the pinned commit isn't in the configured repository", ErrUnavailable)
		}
		return call, strings.TrimSpace(out), done, nil
	}
	if p.Source.Locator == "" {
		return call, "", done, fmt.Errorf("%w: no locator or root", ErrUnavailable)
	}
	// The stored locator is checked again (a signet can arrive by import
	// or migration, past adopt add's check), and decides the credential,
	// before any test rewrite.
	if err := CheckLocator(p.Source.Locator); err != nil && !(testAllowFile && strings.HasPrefix(p.Source.Locator, "file://")) {
		return call, "", done, fmt.Errorf("%w: the stored locator is refused: %v", ErrUnavailable, err)
	}
	// The token goes only to an https locator's fetch: never to a local
	// read, and never into an ssh command's environment. The SSH command
	// goes only to an SSH locator's fetch.
	call = gitCall{}
	switch {
	case strings.HasPrefix(p.Source.Locator, "https://"):
		h, err := basicHeader(p.Local)
		if err != nil {
			return call, "", done, err
		}
		call.header = h
	case SSHLocator(p.Source.Locator):
		if err := sshMissing(p.Local); err != nil {
			return call, "", done, err
		}
	}
	if err := os.MkdirAll(g.Stage, 0o700); err != nil {
		return call, "", done, err
	}
	stage, err := os.MkdirTemp(g.Stage, "fetch-")
	if err != nil {
		return call, "", done, err
	}
	var keys string // the SSH files' copies, in a stage of their own
	done = func() {
		for _, dir := range []string{stage, keys} {
			if dir == "" {
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				g.logf("removing a Git stage: %v", err)
			}
		}
	}
	if SSHLocator(p.Source.Locator) {
		if keys, err = os.MkdirTemp(g.Stage, "fetch-"); err != nil {
			return call, "", done, err
		}
		files, err := checkSSHFiles(p.Local, keys)
		if err != nil {
			return call, "", done, err
		}
		call.ssh, call.redact = sshCommand(files), files.redact
	}
	call.gitDir = stage
	if _, stderr, err := call.run(ctx, "", "init", "--quiet", "--bare", "--object-format="+algorithm); err != nil {
		g.logf("git init: %v: %s", err, logText(stderr))
		return call, "", done, err
	}
	locator := p.Source.Locator
	if testTransport != nil {
		locator = testTransport(locator)
	}
	want := ref
	if !bySHA {
		want = "refs/heads/" + ref
	}
	if _, stderr, err := call.run(ctx, "", "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", "--", locator, want); err != nil {
		g.logf("git fetch for %s: %v: %s", p.Source.ID, err, logText(stderr))
		if ctx.Err() != nil {
			return call, "", done, ctx.Err()
		}
		return call, "", done, fmt.Errorf("%w: the fetch failed", ErrUnavailable)
	}
	out, stderr, err := call.run(ctx, "", "rev-parse", "--verify", "--end-of-options", "FETCH_HEAD^{commit}")
	if err != nil {
		g.logf("git rev-parse FETCH_HEAD: %v: %s", err, logText(stderr))
		return call, "", done, fmt.Errorf("%w: the fetch brought no commit", ErrUnavailable)
	}
	return call, strings.TrimSpace(out), done, nil
}

// logText is Git's stderr made safe for one log line: at most 512 bytes,
// with control and format characters (a remote's text can carry them)
// replaced.
func logText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unprintable(r) {
			return ' '
		}
		return r
	}, s)
	for len(s) > 512 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return strings.TrimSpace(s)
}

// Sweep removes every stage directory left by a run that didn't clean up
// (a crash, or a kill mid-fetch). The server runs it at start, before any
// pull, when no run owns a stage.
func (g Git) Sweep() error {
	entries, err := os.ReadDir(g.Stage)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "fetch-") || strings.HasPrefix(e.Name(), "snapshot-") {
			errs = append(errs, os.RemoveAll(filepath.Join(g.Stage, e.Name())))
		}
	}
	return errors.Join(errs...)
}

func (g Git) logf(format string, args ...any) {
	if g.Log != nil {
		g.Log(format, args...)
	}
}

// tree lists a commit's regular-file blobs. Gitlinks (submodules) and
// symlinks are counted as skipped and never followed; anything else that
// isn't a regular blob refuses the tree.
func tree(ctx context.Context, call gitCall, commit string) ([]treeEntry, int, error) {
	out, _, err := call.run(ctx, "", "ls-tree", "-rz", "--full-tree", "--end-of-options", commit)
	if err != nil {
		return nil, 0, err
	}
	var entries []treeEntry
	skipped := 0
	for _, raw := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if raw == "" {
			continue
		}
		meta, name, ok := strings.Cut(raw, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, 0, fmt.Errorf("%w: an unreadable tree entry", ErrChanged)
		}
		switch {
		case fields[0] == "160000" || fields[0] == "120000": // submodule, symlink
			skipped++
			continue
		case fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755"):
			return nil, 0, fmt.Errorf("%w: an unexpected tree entry", ErrChanged)
		}
		if strings.Trim(fields[2], "0123456789abcdef") != "" || (len(fields[2]) != 40 && len(fields[2]) != 64) {
			return nil, 0, fmt.Errorf("%w: an unexpected object name", ErrChanged)
		}
		entries = append(entries, treeEntry{name: name, object: fields[2]})
	}
	return entries, skipped, nil
}

// blobs reads entries' blobs in batches bounded by the output cap, checking
// each size first (an entry over maxSize is dropped and counted) and each
// blob's hash after. It calls each for every blob read.
func blobs(ctx context.Context, call gitCall, entries []treeEntry, maxSize int, each func(treeEntry, []byte) error) (dropped int, err error) {
	if len(entries) == 0 {
		return 0, nil
	}
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.object + "\n")
	}
	checked, _, err := call.run(ctx, b.String(), "cat-file", "--batch-check")
	if err != nil {
		return 0, err
	}
	lines := strings.Split(checked, "\n")
	if len(lines) != len(entries)+1 {
		return 0, fmt.Errorf("%w: unexpected object sizes", ErrChanged)
	}
	var keep []treeEntry
	for i, line := range lines[:len(entries)] {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != entries[i].object || f[1] != "blob" {
			return 0, fmt.Errorf("%w: an object isn't a blob", ErrChanged)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 {
			return 0, fmt.Errorf("%w: an unreadable object size", ErrChanged)
		}
		if size > maxSize {
			dropped++
			continue
		}
		e := entries[i]
		e.size = size
		keep = append(keep, e)
	}
	for start := 0; start < len(keep); {
		end, n := start, 0
		b.Reset()
		for ; end < len(keep); end++ {
			next := len(keep[end].object) + 32 + keep[end].size
			if end > start && n+next > maxGitOutput {
				break
			}
			n += next
			b.WriteString(keep[end].object + "\n")
		}
		out, _, err := call.run(ctx, b.String(), "cat-file", "--batch")
		if err != nil {
			return 0, err
		}
		for _, e := range keep[start:end] {
			header, rest, ok := strings.Cut(out, "\n")
			if !ok || header != e.object+" blob "+strconv.Itoa(e.size) || len(rest) < e.size+1 || rest[e.size] != '\n' {
				return 0, fmt.Errorf("%w: an unreadable blob", ErrChanged)
			}
			data := []byte(rest[:e.size])
			if blobHash(len(e.object), data) != e.object {
				return 0, fmt.Errorf("%w: a blob doesn't match its hash", ErrChanged)
			}
			if err := each(e, data); err != nil {
				return 0, err
			}
			out = rest[e.size+1:]
		}
		start = end
	}
	return dropped, nil
}

// blobHash is a blob's Git object name, SHA-1 or SHA-256 by its length.
func blobHash(length int, data []byte) string {
	header := "blob " + strconv.Itoa(len(data)) + "\x00"
	if length == 40 {
		h := sha1.New()
		h.Write([]byte(header))
		h.Write(data)
		return hex.EncodeToString(h.Sum(nil))
	}
	h := sha256.New()
	h.Write([]byte(header))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// documentName says whether a tree path is a document a git source adopts:
// Markdown or plain text, outside dotfiles and 2.x's excluded names.
func documentName(name string) bool {
	for _, part := range strings.Split(name, "/") {
		switch part {
		case ".git", ".mandalore", ".my-friday", ".DS_Store", "node_modules", ".venv", "__pycache__":
			return false
		}
	}
	if strings.HasPrefix(path.Base(name), ".") {
		return false
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown", ".txt":
		return true
	}
	return false
}

// GitDocuments is the git adapter: a pinned commit of a repository of
// documents (legacy), one item per Markdown or text file.
type GitDocuments struct {
	Git
	MaxText int // the per-item text limit; larger blobs are left unread and counted
}

// Read reads the source's pinned commit.
func (g GitDocuments) Read(ctx context.Context, p Pull, emit func([]Item, int) error) (Pin, error) {
	if p.Source.Pin == "" {
		return Pin{}, fmt.Errorf("%w: a git source needs a pin", ErrChanged)
	}
	call, commit, done, err := g.repository(ctx, p, p.Source.Pin, true)
	defer done()
	if err != nil {
		return Pin{}, err
	}
	if commit != p.Source.Pin {
		return Pin{}, fmt.Errorf("%w: the repository's commit isn't the pin", ErrChanged)
	}
	entries, skipped, err := tree(ctx, call, commit)
	if err != nil {
		return Pin{}, err
	}
	var docs []treeEntry
	for _, e := range entries {
		if documentName(e.name) && checkExternalID(e.name) == nil {
			docs = append(docs, e)
		} else {
			skipped++
		}
	}
	var batch []Item
	maxText := g.MaxText
	if maxText <= 0 {
		maxText = DefaultLimits.TextPerItem
	}
	// A blob just over the limit is read, so staging refuses and counts it;
	// a far larger one isn't read at all.
	dropped, err := blobs(ctx, call, docs, maxText+1, func(e treeEntry, data []byte) error {
		text := string(data)
		if strings.HasPrefix(text, lfsPointer) || !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
			skipped++ // an LFS pointer (nothing is fetched), or not text
			return nil
		}
		batch = append(batch, Item{ExternalID: e.name, Kind: "document", Title: documentTitle(e.name, text), Text: text, Locator: e.name})
		if len(batch) == folderBatch {
			err := emit(batch, skipped)
			batch, skipped = nil, 0
			return err
		}
		return nil
	})
	if err != nil {
		return Pin{}, err
	}
	if len(batch) > 0 || skipped+dropped > 0 {
		if err := emit(batch, skipped+dropped); err != nil {
			return Pin{}, err
		}
	}
	alg := "git-sha1"
	if len(commit) == 64 {
		alg = "git-sha256"
	}
	return Pin{Algorithm: alg, Value: commit}, nil
}
