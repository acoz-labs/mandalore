package server

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/acoz-labs/mandalore/internal/adoption"
	"github.com/acoz-labs/mandalore/internal/foundlings"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/signetdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

// The admin commands of adoption (`mandalore adopt …`,
// docs/design/3.0/08-adopting-foundlings.md): registering, re-pinning,
// listing and removing sources is the owner's, never a tool's, so no
// agent can add a source or change what the server fetches.

// IngestTokenPrefix starts every ingest token, so one is recognisable in a
// log or a leak report; the token itself is only ever shown once.
const IngestTokenPrefix = "mit_"

// AdoptAddInput is `mandalore adopt add`'s input.
type AdoptAddInput struct {
	ID, Name, Description, Adapter, Mode string
	Locator, Branch, ExpectedSignetID    string
	Pin                                  string
	// InContext lets the source's items join per-prompt context; nil
	// means on, the 3.0 default.
	InContext *bool
}

// AdoptAddResult is its receipt. IngestToken is set once, for a push
// source, and never stored or shown again.
type AdoptAddResult struct {
	Source      memory.AdoptionSource `json:"source"`
	IngestToken string                `json:"ingest_token,omitempty"`
	IngestPath  string                `json:"ingest_path,omitempty"`
}

// signetFor picks the configured signet by slug, or the only one.
func signetFor(c Config, slug string) (SignetConfig, error) {
	if err := c.Validate(); err != nil {
		return SignetConfig{}, err
	}
	for _, s := range c.Signets {
		if s.Slug == slug || slug == "" && len(c.Signets) == 1 {
			return s, nil
		}
	}
	return SignetConfig{}, errors.New("name the signet with --signet: one of the configuration's slugs")
}

// adoptOpenError is openError for a command that may run beside the server.
// When the database's files changed, the running server may hold the only
// copy of the newest saves, so there is one next step, asking that server,
// and no claim about saves or advice to move a file (#501). The server's own
// check runs each minute, hence the wait.
func adoptOpenError(slug string, err error) error {
	cause, _, _ := changeCause("signet "+slug+"'s database", err)
	if cause == "" {
		return openError(slug, err)
	}
	return errors.New(cause + " while this command was opening it, so it stopped. Don't run it again yet. If the server is running, don't stop it or move any file: wait two minutes, then run mandalore server status and follow its advice. If the server is stopped, don't start it until you have followed docs/server.md.")
}

// adoptStore opens a signet for an admin command and its author: the
// owner, on the signet's server device, by the CLI.
func adoptStore(c Config, sc SignetConfig, command string) (*memory.Store, memory.Authorship, error) {
	store, err := memory.OpenDB(sc.Database, memory.DBOptions{Via: signetdb.ViaCLI})
	if err != nil {
		return nil, memory.Authorship{}, adoptOpenError(sc.Slug, err)
	}
	device, err := store.DB().Meta(bg, "server_device_id")
	if err != nil {
		store.Close()
		return nil, memory.Authorship{}, err
	}
	return store, memory.Authorship{DeviceID: device, Actor: c.Owner.Name, Harness: "mandalore " + command}, nil
}

func adoptLine(field, v string, max int) error {
	if strings.TrimSpace(v) == "" || len(v) > max || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("--%s is 1–%d bytes on one line", field, max)
	}
	return nil
}

// checkAdd validates a new source's settings against its adapter.
func checkAdd(sc SignetConfig, in *AdoptAddInput) error {
	if !foundlings.ValidID(in.ID) {
		return errors.New("--id is lowercase letters, digits and hyphens, 3–128 long, starting with a letter")
	}
	if err := adoptLine("name", in.Name, 256); err != nil {
		return err
	}
	if err := adoptLine("description", in.Description, 1024); err != nil {
		return err
	}
	modes, ok := adoption.Modes[in.Adapter]
	if !ok {
		return errors.New("--adapter is signet2, git, folder or push")
	}
	if in.Mode == "" {
		in.Mode = modes[0]
	}
	if !slices.Contains(modes, in.Mode) {
		return fmt.Errorf("a %s source's --mode is %s", in.Adapter, strings.Join(modes, " or "))
	}
	local := sc.adoptionSource(in.ID)
	switch in.Adapter {
	case "signet2", "git":
		if in.Locator == "" && local.Root == "" {
			return fmt.Errorf("a %s source needs --locator, or a root in the signet's adoption configuration", in.Adapter)
		}
	default:
		if in.Locator != "" {
			return fmt.Errorf("a %s source has no locator", in.Adapter)
		}
	}
	if in.Locator != "" {
		if err := adoption.CheckLocator(in.Locator); err != nil {
			return err
		}
	}
	if in.Adapter == "signet2" {
		if in.Branch == "" {
			in.Branch = "main"
		}
		if !foundlings.ValidID(in.ExpectedSignetID) {
			return errors.New("a signet2 source needs --expected-signet-id, the 2.x signet's ID")
		}
	} else if in.Branch != "" || in.ExpectedSignetID != "" {
		return errors.New("only a signet2 source takes --branch and --expected-signet-id")
	}
	if in.Branch != "" {
		if err := adoption.CheckBranch(in.Branch); err != nil {
			return err
		}
	}
	switch {
	case in.Adapter == "git":
		if in.Pin == "" {
			return errors.New("a git source needs --pin, the commit to adopt")
		}
	case in.Adapter == "folder" && in.Mode == "legacy":
		// No pin: the first sync records the folder's digest.
	default:
		if in.Pin != "" {
			return errors.New("only a legacy git or folder source takes --pin")
		}
	}
	if in.Adapter == "folder" && local.Root == "" {
		return errors.New("a folder source needs its root in the signet's adoption configuration first")
	}
	return nil
}

func pinFor(adapter, pin string) (alg string, err error) {
	if pin == "" {
		return "", nil
	}
	if adapter == "git" {
		return adoption.CommitPin(pin)
	}
	return "sha256", adoption.DigestPin(pin)
}

// AdoptAdd registers a source. A push source also gets its ingest token,
// returned once and stored only as its hash.
func AdoptAdd(c Config, slug string, in AdoptAddInput, now time.Time) (AdoptAddResult, error) {
	var out AdoptAddResult
	sc, err := signetFor(c, slug)
	if err != nil {
		return out, err
	}
	if err := checkAdd(sc, &in); err != nil {
		return out, err
	}
	alg, err := pinFor(in.Adapter, in.Pin)
	if err != nil {
		return out, err
	}
	src := memory.AdoptionSource{ID: in.ID, Name: in.Name, Description: in.Description, Adapter: in.Adapter, Mode: in.Mode,
		Locator: in.Locator, Branch: in.Branch, ExpectedSignetID: in.ExpectedSignetID, PinAlgorithm: alg, Pin: in.Pin,
		InContext: in.InContext == nil || *in.InContext, State: "active"}
	// A push source's token hash is stored first, so a source is never
	// left without one; if adding the source then fails, the hash goes.
	var token string
	var state *serverdb.Store
	if in.Adapter == "push" {
		if state, err = serverdb.Open(bg, c.ServerDB()); err != nil {
			return out, fmt.Errorf("server.db unavailable; nothing was added: %w", err)
		}
		defer state.Close()
		token = IngestTokenPrefix + secret()
		if err := state.PutIngestToken(bg, hashSecret(token), sc.Slug, in.ID, now.UnixNano()); err != nil {
			return out, fmt.Errorf("the ingest token can't be stored; nothing was added: %w", err)
		}
	}
	store, author, err := adoptStore(c, sc, "adopt add")
	if err == nil {
		defer store.Close()
		err = store.AddAdoptionSource(src, author)
	}
	if err != nil {
		if state != nil {
			if _, rerr := state.DeleteIngestToken(bg, hashSecret(token)); rerr != nil {
				return out, fmt.Errorf("%w; and the new token's hash couldn't be removed from server.db: %v", err, rerr)
			}
		}
		return out, err
	}
	out.Source = src
	if token != "" {
		out.IngestToken, out.IngestPath = token, "/ingest/"+in.ID
	}
	return out, nil
}

// AdoptRemoveResult is `mandalore adopt remove`'s receipt.
type AdoptRemoveResult struct {
	SourceID      string `json:"source_id"`
	ItemsDeleted  int    `json:"items_deleted"`
	TokensRevoked int    `json:"tokens_revoked"`
}

// AdoptRemove revokes a source's ingest tokens, then deletes all its items
// in one signet transaction and marks it removed. Records saved from its
// items keep their copies.
func AdoptRemove(c Config, slug, id string) (AdoptRemoveResult, error) {
	out := AdoptRemoveResult{SourceID: id}
	sc, err := signetFor(c, slug)
	if err != nil {
		return out, err
	}
	store, author, err := adoptStore(c, sc, "adopt remove")
	if err != nil {
		return out, err
	}
	defer store.Close()
	if _, err := store.AdoptionSourceByID(id); errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("no adoption source %s", id)
	} else if err != nil {
		return out, err
	}
	state, err := serverdb.Open(bg, c.ServerDB())
	if err != nil {
		return out, fmt.Errorf("server.db unavailable; nothing removed: %w", err)
	}
	defer state.Close()
	if out.TokensRevoked, err = state.RevokeIngestTokens(bg, sc.Slug, id); err != nil {
		return out, fmt.Errorf("its ingest tokens couldn't be revoked; nothing was removed: %w", err)
	}
	out.ItemsDeleted, err = store.RemoveAdoptionSource(id, author)
	switch {
	case errors.Is(err, memory.ErrSourceInactive):
		return out, fmt.Errorf("adoption source %s is already removed", id)
	case err != nil && out.TokensRevoked > 0:
		return out, fmt.Errorf("its %d ingest tokens were revoked, but its items weren't removed (run the command again): %w", out.TokensRevoked, err)
	}
	return out, err
}

// AdoptRepinInput is `mandalore adopt repin`'s input.
type AdoptRepinInput struct {
	Pin       string
	ClearPin  bool
	Resume    bool
	InContext *bool
}

// AdoptRepin changes a source's pin, resumes it, or turns its items'
// per-prompt context on or off, as one settings revision.
func AdoptRepin(c Config, slug, id string, in AdoptRepinInput) (memory.AdoptionSource, error) {
	sc, err := signetFor(c, slug)
	if err != nil {
		return memory.AdoptionSource{}, err
	}
	if in.Pin == "" && !in.ClearPin && !in.Resume && in.InContext == nil {
		return memory.AdoptionSource{}, errors.New("adopt repin needs --pin, --clear-pin, --resume or --in-context")
	}
	store, author, err := adoptStore(c, sc, "adopt repin")
	if err != nil {
		return memory.AdoptionSource{}, err
	}
	defer store.Close()
	src, err := store.AdoptionSourceByID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return src, fmt.Errorf("no adoption source %s", id)
	}
	if err != nil {
		return src, err
	}
	change := memory.SourceChange{Resume: in.Resume, InContext: in.InContext}
	switch {
	case in.Pin != "" && in.ClearPin:
		return src, errors.New("give --pin or --clear-pin, not both")
	case in.Pin != "" && (src.Adapter == "git" || src.Adapter == "folder" && src.Mode == "legacy"):
		alg, err := pinFor(src.Adapter, in.Pin)
		if err != nil {
			return src, err
		}
		change.Pin, change.PinAlgorithm = &in.Pin, &alg
	case in.ClearPin && src.Adapter == "folder" && src.Mode == "legacy":
		empty := ""
		change.Pin, change.PinAlgorithm = &empty, &empty
	case in.Pin != "" || in.ClearPin:
		return src, errors.New("--pin is for a git or legacy folder source, --clear-pin for a legacy folder source")
	}
	out, err := store.ChangeAdoptionSource(id, change, author)
	if errors.Is(err, memory.ErrSourceInactive) {
		return out, fmt.Errorf("adoption source %s is removed", id)
	}
	return out, err
}

// AdoptListItem is one source in `mandalore adopt list`.
type AdoptListItem struct {
	memory.AdoptionSource
	Items   int                        `json:"items"`
	LastRun *memory.AdoptionRunSummary `json:"last_run,omitempty"`
	// Credential is the credential kind the source's fetch uses (none,
	// https_token, ssh_key); MissingSettings the settings its locator needs
	// that the configuration lacks. Never a path or a secret.
	Credential      string   `json:"credential"`
	MissingSettings []string `json:"missing_settings,omitempty"`
}

// AdoptList lists a signet's sources with their item counts and last runs.
// w gets a warning when the signet's -wal may not be its own.
func AdoptList(c Config, slug string, w *sqlstore.Warnings) ([]AdoptListItem, error) {
	sc, err := signetFor(c, slug)
	if err != nil {
		return nil, err
	}
	store, log, err := c.openReport(sc)
	if err != nil {
		return nil, reportText(err, "signet "+sc.Slug+": cannot open its database")
	}
	defer store.Close()
	w.Add(log)
	return adoptList(sc, store)
}

func adoptList(sc SignetConfig, store *memory.Store) ([]AdoptListItem, error) {
	sources, err := store.AdoptionSources()
	if err != nil {
		return nil, err
	}
	out := make([]AdoptListItem, 0, len(sources))
	for _, s := range sources {
		item := AdoptListItem{AdoptionSource: s}
		item.Credential, item.MissingSettings = sc.credential(s)
		if item.Items, item.LastRun, err = store.AdoptionSummary(s.ID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}
