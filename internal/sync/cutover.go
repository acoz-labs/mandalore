package signetsync

import (
	"context"
	"strconv"
	"strings"
)

// CloneState compares a 1.x clone with its origin for the 2.0 cutover. It is
// read-only: it lists the remote ref but never fetches.
type CloneState struct {
	Head       string `json:"head"`
	RemoteHead string `json:"remote_head,omitempty"`
	// Remote is current, ahead (the clone is behind), diverged,
	// ahead-or-diverged (the remote commit is not local), unreachable or none.
	Remote      string   `json:"remote"`
	Uncommitted []string `json:"uncommitted"`
	Unpushed    int      `json:"unpushed_commits"`
}

func (s *Synchronizer) InspectClone(ctx context.Context) (CloneState, error) {
	out := CloneState{Uncommitted: []string{}}
	if err := s.boundary(ctx); err != nil {
		return out, err
	}
	var err error
	if out.Head, err = s.head(ctx); err != nil {
		return out, err
	}
	status, err := s.gitOutput(ctx, commandOutputLimit, "status", "--porcelain", "-z", "--untracked-files=all", "--", ".", ":!.mandalore", ":!.DS_Store")
	if err != nil {
		return out, err
	}
	for _, entry := range strings.Split(status, "\x00") {
		if len(entry) > 3 {
			out.Uncommitted = append(out.Uncommitted, entry[3:])
		}
	}
	ignored, err := s.ignoredPortable(ctx)
	if err != nil {
		return out, err
	}
	out.Uncommitted = append(out.Uncommitted, ignored...)
	remote, err := s.git(ctx, "remote", "get-url", "--all", "origin")
	if isExit(err, 2) {
		out.Remote = "none"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if out.RemoteHead, err = s.remoteHead(ctx, remote); err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.Remote = "unreachable"
		return out, nil
	}
	if out.Remote, err = s.RemoteState(ctx, remote, "", false); err != nil {
		return out, err
	}
	if out.Head != "" && (out.Remote == RemoteCurrent || out.Remote == RemoteDiverged) {
		args := []string{"rev-list", "--count", out.Head}
		if out.RemoteHead != "" {
			args = append(args, "^"+out.RemoteHead)
		}
		count, err := s.git(ctx, args...)
		if err != nil {
			return out, err
		}
		if out.Unpushed, err = strconv.Atoi(count); err != nil {
			return out, err
		}
	}
	return out, nil
}
