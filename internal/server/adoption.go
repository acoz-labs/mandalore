package server

import (
	"context"
	"log"
	"path/filepath"
	"time"

	"github.com/acoz-labs/mandalore/internal/adoption"
)

// recoverAdoption runs in Start, before anything serves, so no new run can
// begin before interrupted ones are failed and their staging dropped: each
// signet's leftover Git stages are removed and its interrupted runs ended.
// It returns, by signet, the commits left part way, which adoptLoop
// finishes.
func (s *Server) recoverAdoption(ctx context.Context) map[*signet][]string {
	committing := map[*signet][]string{}
	for _, g := range s.signets {
		// No run owns a Git stage yet: remove what a crash or a kill left.
		if err := (adoption.Git{Stage: gitStage(g.memory.LocalDir())}).Sweep(); err != nil {
			s.log.Printf("adoption %s: cannot remove leftover Git stages: %v", g.config.Slug, err)
		}
		ids, err := g.adoption.RecoverRuns(ctx)
		if err != nil {
			s.log.Printf("adoption %s: cannot recover its runs: %v", g.config.Slug, err)
		}
		committing[g] = ids
	}
	return committing
}

// adoptLoop runs adoption: it finishes the commits recoverAdoption found
// left part way, then, every timing.adopt, each signet's due sources pull.
// It returns once ctx ends and its pulls have stopped.
func (s *Server) adoptLoop(ctx context.Context, committing map[*signet][]string) {
	for g, ids := range committing {
		g.adoption.FinishCommits(ctx, ids)
	}
	defer func() {
		for _, g := range s.signets {
			g.pulls.Wait()
		}
	}()
	t := time.NewTicker(s.timing.adopt)
	defer t.Stop()
	for {
		for _, g := range s.signets {
			g.pulls.Tick(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// adapters are the pull adapters a signet's manager runs: folders, pinned
// Git repositories of documents, and 2.x signets. Git work happens in a
// stage under the signet's local directory, removed after each run.
func adapters(c Config, sc SignetConfig, localDir string, logger *log.Logger) map[string]adoption.Adapter {
	g := adoption.Git{Stage: gitStage(localDir), Log: logger.Printf}
	return map[string]adoption.Adapter{
		"folder":  adoption.Folder{Avoid: c.ownDirectories()},
		"git":     adoption.GitDocuments{Git: g, MaxText: sc.adoptionLimits().TextPerItem},
		"signet2": adoption.Signet2{Git: g},
	}
}

// gitStage is where a signet's Git sources are fetched and snapshotted.
func gitStage(localDir string) string { return filepath.Join(localDir, "adoption-git") }
