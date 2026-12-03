package server

import (
	"context"
	"time"
)

// adoptLoop runs adoption: at start, each signet's interrupted runs are
// failed and any commit left part way is finished from staging; then,
// every timing.adopt, each signet's due sources pull. It returns once ctx
// ends and its pulls have stopped.
func (s *Server) adoptLoop(ctx context.Context) {
	for _, g := range s.signets {
		if err := g.adoption.Recover(ctx); err != nil {
			s.log.Printf("adoption %s: cannot recover its runs: %v", g.config.Slug, err)
		}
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
