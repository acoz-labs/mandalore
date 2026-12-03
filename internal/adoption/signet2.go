package adoption

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/memory"
	"golang.org/x/text/unicode/norm"
)

// 2.x's bounds on a canon snapshot, kept: a canon source the 2.x server
// served fits them.
const (
	canonMaxFiles = 10000
	canonMaxFile  = 4 << 20
	canonMaxBytes = 64 << 20
)

// Signet2 is the signet2 adapter: a 2.x signet's Git repository, its
// tracked branch head fetched (or read from a configured local root),
// validated by the 2.x reader in the binary, and every current, visible
// record head adopted (08-adopting-foundlings.md, First adapters).
type Signet2 struct {
	Git
}

// Read reads the branch head.
func (a Signet2) Read(ctx context.Context, p Pull, emit func([]Item, int) error) (Pin, error) {
	branch := p.Source.Branch
	if branch == "" {
		branch = "main"
	}
	if err := CheckBranch(branch); err != nil {
		return Pin{}, fmt.Errorf("%w: %v", ErrChanged, err)
	}
	call, commit, done, err := a.repository(ctx, p, branch, false)
	defer done()
	if err != nil {
		return Pin{}, err
	}
	entries, _, err := tree(ctx, call, commit)
	if err != nil {
		return Pin{}, err
	}
	// Only the signet's own paths, as 2.x's canon fetch kept.
	var files []treeEntry
	for _, e := range entries {
		if e.name != "signet.json" && !strings.HasPrefix(e.name, "memory/") && !strings.HasPrefix(e.name, "provenance/") && !strings.HasPrefix(e.name, "foundlings/") {
			continue
		}
		if strings.Count(e.name, "/") > 32 || checkExternalID(e.name) != nil || len(files) == canonMaxFiles {
			return Pin{}, fmt.Errorf("%w: the signet's tree is outside 2.x's bounds", ErrChanged)
		}
		files = append(files, e)
	}
	if err := os.MkdirAll(a.Stage, 0o700); err != nil {
		return Pin{}, err
	}
	snapshot, err := os.MkdirTemp(a.Stage, "snapshot-")
	if err != nil {
		return Pin{}, err
	}
	defer func() {
		if err := os.RemoveAll(snapshot); err != nil {
			a.logf("removing a canon snapshot: %v", err)
		}
	}()
	// Names differing only in case, or only in Unicode normalization
	// (NFC against NFD), would overwrite each other on a filesystem that
	// folds them (macOS's default): refused.
	folded := map[string]bool{}
	for _, e := range files {
		k := strings.ToLower(norm.NFC.String(e.name))
		if folded[k] {
			return Pin{}, fmt.Errorf("%w: two paths differ only in case or Unicode normalization", ErrChanged)
		}
		folded[k] = true
	}
	total := 0
	dropped, err := blobs(ctx, call, files, canonMaxFile, func(e treeEntry, data []byte) error {
		if total += len(data); total > canonMaxBytes {
			return &LimitError{"2.x canon snapshot (64 MiB)"}
		}
		path := filepath.Join(snapshot, filepath.FromSlash(e.name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o600)
	})
	if err != nil {
		return Pin{}, err
	}
	if dropped > 0 {
		return Pin{}, &LimitError{"2.x canon file (4 MiB)"}
	}
	// The 2.x reader validates the whole snapshot before anything is read.
	svc, err := memory.OpenReadOnlyService(snapshot)
	if err != nil {
		a.logf("2.x reader refused %s: %v", p.Source.ID, err)
		return Pin{}, fmt.Errorf("%w: the 2.x reader refused the signet", ErrChanged)
	}
	if svc.ID() != p.Source.ExpectedSignetID {
		return Pin{}, fmt.Errorf("%w: the signet's ID isn't the expected one", ErrChanged)
	}
	heads, err := svc.AdoptableHeads()
	if err != nil {
		a.logf("2.x reader on %s: %v", p.Source.ID, err)
		return Pin{}, fmt.Errorf("%w: the 2.x reader refused the signet", ErrChanged)
	}
	sort.Slice(heads, func(i, j int) bool {
		if heads[i].RecordID != heads[j].RecordID {
			return heads[i].RecordID < heads[j].RecordID
		}
		return heads[i].ID < heads[j].ID
	})
	var batch []Item
	for _, h := range heads {
		id := h.RecordID
		if h.Conflict {
			id = h.RecordID + "#" + h.ID
		}
		at := ""
		if t, err := time.Parse(time.RFC3339Nano, h.RecordedAt); err == nil {
			at = t.UTC().Format(time.RFC3339Nano)
		}
		batch = append(batch, Item{ExternalID: id, Kind: h.Kind, Title: oneLineTitle(h.Summary), Text: h.Body, Topic: oneLineTitle(h.Topic),
			Author: oneLineTitle(h.Authorship.Actor), At: at, Locator: "memory/records/" + h.RecordID + "/" + h.ID + ".json"})
		if len(batch) == folderBatch {
			if err := emit(batch, 0); err != nil {
				return Pin{}, err
			}
			batch = nil
		}
	}
	if len(batch) > 0 {
		if err := emit(batch, 0); err != nil {
			return Pin{}, err
		}
	}
	alg := "git-sha1"
	if len(commit) == 64 {
		alg = "git-sha256"
	}
	return Pin{Algorithm: alg, Value: commit}, nil
}
