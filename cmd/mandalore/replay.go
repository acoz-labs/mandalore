package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/embedder"
	"github.com/acoz-labs/mandalore/internal/evaluation"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

const replayUsage = "eval replay requires --signet DATABASE, --embedder FILE and --prompt-file FILE; it takes [--given ID,…] [--out DIR]"

// makeReplayDir makes a replay's working directory. It is under /tmp, not the
// system's temporary folder: the embedder's socket path must stay under a Unix
// socket's 103 bytes. Its test wraps it to learn which directory a replay made.
var makeReplayDir = func() (string, error) { return os.MkdirTemp("/tmp", "mandalore-replay-") }

// runReplay is `mandalore eval replay` (#478): the meaning gate's answer to
// one prompt on a copy of a signet. The prompt comes from a file, so it
// stays out of the command line, and the output holds record IDs and
// figures only, on stdout or in DIR/replay.json outside any Git repository.
//
// The given signet is never used in place: it is opened read-only
// (mode=ro), so a leftover -wal never changes it, and copied with VACUUM
// INTO into a private temporary directory, which the embedder's socket
// shares and which is removed at the end.
func runReplay(args []string, out, errout io.Writer) int {
	f := flag.NewFlagSet("eval replay", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	signetPath := f.String("signet", "", "The signet.db to replay on, read-only")
	embedderFile := f.String("embedder", "", "JSON file holding embeddinggemma's \"embedder\" object")
	promptFile := f.String("prompt-file", "", "File holding the prompt")
	givenList := f.String("given", "", "Record IDs the session was already given, comma-separated")
	dir := f.String("out", "", "New output directory, outside any Git repository; stdout without it")
	if err := f.Parse(args); err != nil || f.NArg() != 0 || *signetPath == "" || *embedderFile == "" || *promptFile == "" {
		return bad(out, replayUsage)
	}
	if *dir != "" {
		if err := evaluation.CheckOutputDir(*dir); err != nil {
			return emit(out, api.Failure("eval.output_refused", err.Error(), false))
		}
	}
	prompt, err := os.ReadFile(*promptFile)
	if err != nil {
		return emit(out, api.Failure("input.invalid", "Cannot read the prompt file.", false))
	}
	var given []string
	for _, id := range strings.Split(*givenList, ",") {
		if id = strings.TrimSpace(id); id != "" {
			given = append(given, id)
		}
	}
	work, err := makeReplayDir()
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot create a working directory: "+err.Error(), false))
	}
	defer os.RemoveAll(work)
	copyPath := filepath.Join(work, "signet.db")
	var warnings sqlstore.Warnings
	if err := copySignet(*signetPath, copyPath, &warnings); err != nil {
		return emit(out, api.Failure("input.invalid", "Cannot copy the signet read-only: "+err.Error(), false))
	}
	m, err := memory.OpenReadOnlyServiceDB(copyPath, memory.DBOptions{LocalDir: filepath.Join(work, "local")})
	if err != nil {
		return report(out, errout, warnings, api.Failure("input.invalid", "Cannot open the copy: "+err.Error(), false))
	}
	defer m.Close()
	m.CacheReads()
	state := filepath.Join(work, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		return report(out, errout, warnings, api.Failure("eval.failed", err.Error(), false))
	}
	sup, err := startModel(*embedderFile, "embedder", state, embedder.NewSupervisor)
	if err != nil {
		return report(out, errout, warnings, api.Failure("eval.failed", "Cannot run the embedder: "+err.Error(), false))
	}
	defer sup.Stop()
	// Interrupted, the replay still stops its llama-server and removes its
	// working directory.
	interrupted, finished := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer func() { signal.Stop(interrupted); close(finished) }()
	go func() {
		select {
		case <-interrupted:
			sup.Stop()
			m.Close()
			os.RemoveAll(work)
			os.Exit(130)
		case <-finished:
		}
	}()
	r, err := server.ReplayPrompt(context.Background(), m, sup.Client(), sup.Version(), string(prompt), given)
	if err != nil {
		return report(out, errout, warnings, api.Failure("eval.failed", err.Error(), false))
	}
	if *dir == "" {
		return report(out, errout, warnings, api.Success(r))
	}
	raw, _ := json.MarshalIndent(r, "", "  ")
	if err := os.MkdirAll(*dir, 0o700); err == nil {
		err = os.WriteFile(filepath.Join(*dir, "replay.json"), append(raw, '\n'), 0o600)
	}
	if err != nil {
		return report(out, errout, warnings, api.Failure("eval.failed", err.Error(), false))
	}
	return report(out, errout, warnings, api.Success(map[string]any{"out": *dir}))
}

// copySignet copies the signet at src into dst through SQLite, whole, with
// VACUUM INTO, from the read-only open every reporting command uses: a
// leftover -wal's content is copied and left as it was.
func copySignet(src, dst string, warnings *sqlstore.Warnings) error {
	m, err := openEvalSignet(src, warnings)
	if err != nil {
		return err
	}
	defer m.Close()
	store, err := m.Store()
	if err != nil {
		return err
	}
	conn, err := store.DB().Reader().Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	// query_only refuses VACUUM INTO, though it writes only the copy; the
	// file itself is open mode=ro.
	if _, err := conn.ExecContext(context.Background(), "PRAGMA query_only = 0"); err != nil {
		return err
	}
	_, err = conn.ExecContext(context.Background(), "VACUUM INTO ?", dst)
	return err
}
