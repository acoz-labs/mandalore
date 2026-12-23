package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"net/url"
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
)

const replayUsage = "eval replay requires --signet DATABASE, --embedder FILE and --prompt-file FILE; it takes [--given ID,…] [--out DIR]"

// runReplay is `mandalore eval replay` (#478): the meaning gate's answer to
// one prompt on a copy of a signet. The prompt comes from a file, so it
// stays out of the command line, and the output holds record IDs and
// figures only, on stdout or in DIR/replay.json outside any Git repository.
//
// The given signet is never used in place: it is opened read-only
// (mode=ro), so a leftover -wal never changes it, and copied with VACUUM
// INTO into a private temporary directory, which the embedder's socket
// shares and which is removed at the end.
func runReplay(args []string, out io.Writer) int {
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
	// Under /tmp, not the system's temporary folder: the embedder's socket
	// path must stay under a Unix socket's 103 bytes.
	work, err := os.MkdirTemp("/tmp", "mandalore-replay-")
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot create a working directory: "+err.Error(), false))
	}
	defer os.RemoveAll(work)
	copyPath := filepath.Join(work, "signet.db")
	if err := copySignet(*signetPath, copyPath); err != nil {
		return emit(out, api.Failure("input.invalid", "Cannot copy the signet read-only: "+err.Error(), false))
	}
	m, err := memory.OpenReadOnlyServiceDB(copyPath, memory.DBOptions{LocalDir: filepath.Join(work, "local")})
	if err != nil {
		return emit(out, api.Failure("input.invalid", "Cannot open the copy: "+err.Error(), false))
	}
	defer m.Close()
	m.CacheReads()
	state := filepath.Join(work, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		return emit(out, api.Failure("eval.failed", err.Error(), false))
	}
	sup, err := startModel(*embedderFile, "embedder", state, embedder.NewSupervisor)
	if err != nil {
		return emit(out, api.Failure("eval.failed", "Cannot run the embedder: "+err.Error(), false))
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
		return emit(out, api.Failure("eval.failed", err.Error(), false))
	}
	if *dir == "" {
		return emit(out, api.Success(r))
	}
	raw, _ := json.MarshalIndent(r, "", "  ")
	if err := os.MkdirAll(*dir, 0o700); err == nil {
		err = os.WriteFile(filepath.Join(*dir, "replay.json"), append(raw, '\n'), 0o600)
	}
	if err != nil {
		return emit(out, api.Failure("eval.failed", err.Error(), false))
	}
	return emit(out, api.Success(map[string]any{"out": *dir}))
}

// copySignet copies the database at src into dst through SQLite, whole,
// with VACUUM INTO. It opens src read-only (mode=ro), so nothing is
// checkpointed into it: a leftover -wal's content is copied and left as it
// was. With no -wal beside it the file is complete, and it is also opened
// immutable, so SQLite creates no -wal or -shm there; a -wal with no -shm
// is read from a copy in dst's directory.
func copySignet(src, dst string) error {
	abs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return err
	}
	query := "?mode=ro"
	_, walErr := os.Lstat(abs + "-wal")
	_, shmErr := os.Lstat(abs + "-shm")
	switch {
	case errors.Is(walErr, fs.ErrNotExist):
		query += "&immutable=1"
	case errors.Is(shmErr, fs.ErrNotExist):
		// A -wal with no -shm has no live connection (a live WAL database
		// always has its -shm), and SQLite would create a -shm beside it
		// even read-only: read a copy of the two files instead.
		staged := filepath.Join(filepath.Dir(dst), "given.db")
		for _, suffix := range []string{"", "-wal"} {
			raw, err := os.ReadFile(abs + suffix)
			if err == nil {
				err = os.WriteFile(staged+suffix, raw, 0o600)
			}
			if err != nil {
				return err
			}
		}
		abs = staged
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: abs}).EscapedPath()+query)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec("VACUUM INTO ?", dst)
	return err
}
