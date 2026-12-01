package evaluation

import (
	"fmt"

	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// bin/eval-baseline also copies set.go and run.go into a v2.5.1 worktree,
// so they use only APIs v2.5.1 has; building a SQLite signet lives here.

// SignetID is every evaluation signet's ID. It has a 2.x ID's shape and
// length, so the per-prompt context's bytes compare like for like with
// v2.5.1's (its scopes line names the signet), and a run is reproducible.
const SignetID = "signet-00000000000000000000000000e7a1ed"

// Build writes the set's records into a new signet.db at path with the
// engine's own sourced writes and returns a service over it, as a server
// serves a signet.
func Build(s *Set, path string) (*memory.Service, error) {
	store, err := memory.CreateDB(path, memory.CreateDBInput{SignetID: SignetID, Name: "Synthetic selection evaluation", DeviceID: Author.DeviceID, DeviceLabel: "Synthetic evaluation host"})
	if err != nil {
		return nil, err
	}
	revisions, sources := s.Revisions(store.Signet.ID)
	for i, r := range revisions {
		if err := store.PutSourced(r, sources[i]); err != nil {
			store.Close()
			return nil, fmt.Errorf("%s: %w", r.ID, err)
		}
	}
	if err := store.Close(); err != nil {
		return nil, err
	}
	return memory.OpenServiceDB(path, Author, memory.DBOptions{Via: signetdb.ViaCLI})
}
