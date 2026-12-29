package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/droid"
	"github.com/acoz-labs/mandalore/internal/server"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
)

type serverFlags struct {
	signet, client, scope, role string
	installation, format        string
	label                       string // the one argument of server clients label
	labels                      []string
	bounty, since               string
	replace, requeue            bool
}

// serverConfig parses --config and the extra flags a command allows.
func serverConfig(name string, args []string, out io.Writer, allowed ...string) (server.Config, serverFlags, int, bool) {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var v serverFlags
	path := f.String("config", "", "Server configuration file")
	f.StringVar(&v.signet, "signet", "", "Signet slug")
	f.StringVar(&v.client, "client", "", "OAuth client ID")
	f.StringVar(&v.installation, "installation", "", "OAuth client installation ID")
	f.StringVar(&v.scope, "scope", "", "read or read-write")
	f.StringVar(&v.role, "role", "", "agent or droid")
	f.StringVar(&v.format, "format", "json", "json or text")
	f.BoolVar(&v.replace, "replace", false, "Make the new passkey the only one")
	f.StringVar(&v.bounty, "bounty", "", "KIND:ID of a bounty")
	f.BoolVar(&v.requeue, "requeue", false, "Offer a link job's records again at once")
	f.StringVar(&v.since, "since", "", "An RFC 3339 time")
	// Arguments may sit between flags; only a command that allows "label"
	// takes one, the label.
	var rest []string
	err := f.Parse(args)
	for err == nil && f.NArg() > 0 {
		rest = append(rest, f.Arg(0))
		err = f.Parse(f.Args()[1:])
	}
	want := 0
	if slices.Contains(allowed, "label") {
		want = 1
	}
	// "labels" takes one or more, only with --requeue (upkeep revert
	// --requeue, #410); otherwise "label" takes exactly one, as before.
	many := slices.Contains(allowed, "labels") && v.requeue && len(rest) > 0
	ok := err == nil && *path != "" && (len(rest) == want || many) && (v.format == "json" || v.format == "text")
	if len(rest) == 1 {
		v.label = rest[0]
	}
	v.labels = rest
	f.Visit(func(fl *flag.Flag) {
		if fl.Name != "config" && !slices.Contains(allowed, fl.Name) {
			ok = false
		}
	})
	if !ok {
		return server.Config{}, v, bad(out, "Use "+name+" --config FILE with only its documented flags; see --help."), false
	}
	c, err := server.LoadConfig(*path)
	if err != nil {
		return c, v, bad(out, err.Error()), false
	}
	return c, v, 0, true
}

// runServe serves until interrupted. Logs go to errout; stdout carries only
// a machine-readable failure.
func runServe(ctx context.Context, args []string, out, errout io.Writer) int {
	c, _, code, ok := serverConfig("serve", args, out)
	if !ok {
		return code
	}
	// The build string, like the executable path server.New resolves, is
	// fixed now, at start: a binary swapped in later never passes for this
	// one (#332 review).
	c.ExtractBuild, c.ExtractWarm = extractBuild(), true
	s, err := server.New(c, errout)
	if err != nil {
		return emit(out, api.Failure("server.invalid", err.Error(), false))
	}
	if err := s.Run(ctx); err != nil {
		if errors.Is(err, server.ErrPagesListen) {
			return emit(out, api.Failure("server.failed", "Server not started: it can't listen on pages_listen ("+c.PagesListen+"). Another program may hold that port and be answering at pages_url: stop the proxy there at once, then find that program.", false))
		}
		return emit(out, api.Failure("server.failed", "Server stopped unexpectedly; inspect the listen address.", false))
	}
	return 0
}

const serverUsage = "Use server status|clients list|clients label|clients prune|clients revoke|clients set-scope|clients role|owner enroll|install-launchd --config FILE, server uninstall-launchd, or server migrate."

func runServer(ctx context.Context, args []string, input io.Reader, out, errout io.Writer) int {
	if len(args) == 0 {
		return bad(out, serverUsage)
	}
	switch args[0] {
	case "migrate":
		return runMigrate(ctx, args[1:], out)
	case "install-launchd", "uninstall-launchd":
		return runLaunchd(ctx, args[0] == "install-launchd", args[1:], input, out, errout)
	case "status":
		c, _, code, ok := serverConfig("server status", args[1:], out)
		if !ok {
			return code
		}
		var warnings sqlstore.Warnings
		statuses, err := server.Status(ctx, c, &warnings)
		if err != nil {
			return report(out, errout, warnings, api.Failure("server.invalid", err.Error(), false))
		}
		return report(out, errout, warnings, api.Success(statuses))
	case "canon":
		// Retired with the foundling tools (#349 PR 5): canon foundlings are
		// adoption sources now, pulled on their schedule.
		return bad(out, "server canon refresh is retired: canon foundlings are adoption sources, pulled on their schedule; see mandalore adopt list.")
	case "clients":
		if len(args) > 1 {
			return runClients(args[1], args[2:], out, errout)
		}
	case "owner":
		if len(args) > 1 && args[1] == "enroll" {
			c, f, code, ok := serverConfig("server owner enroll", args[2:], out, "replace")
			if !ok {
				return code
			}
			link, expires, err := server.EnrollOwner(c, f.replace)
			if err != nil {
				return emit(out, api.Failure("server.invalid", err.Error(), false))
			}
			return emit(out, api.Success(map[string]any{"link": link, "expires": expires.UTC().Format(time.RFC3339),
				"notice": "Open this one-time link in the browser that will hold the owner passkey. It works once, for 10 minutes."}))
		}
	}
	return bad(out, serverUsage)
}

func runClients(command string, args []string, out, errout io.Writer) int {
	switch command {
	case "list":
		c, f, code, ok := serverConfig("server clients list", args, out, "format")
		if !ok {
			return code
		}
		var warnings sqlstore.Warnings
		clients, err := server.Clients(c, &warnings)
		if err != nil {
			return report(out, errout, warnings, api.Failure("server.invalid", err.Error(), false))
		}
		if f.format == "text" {
			warn(errout, warnings)
			printClients(out, clients)
			return 0
		}
		return report(out, errout, warnings, api.Success(clients))
	case "label":
		c, f, code, ok := serverConfig("server clients label", args, out, "installation", "label")
		if !ok || f.installation == "" {
			return orUsage(out, code, ok, "Use server clients label --config FILE --installation ID TEXT; an empty TEXT removes the label.")
		}
		if err := server.LabelInstallation(c, f.installation, f.label); err != nil {
			return emit(out, api.Failure("client.refused", err.Error(), false))
		}
		return emit(out, api.Success(map[string]any{"installation": f.installation, "label": strings.TrimSpace(f.label)}))
	case "prune":
		c, _, code, ok := serverConfig("server clients prune", args, out)
		if !ok {
			return code
		}
		pruned, err := server.PruneInstallations(c)
		if err != nil {
			return emit(out, api.Failure("client.refused", err.Error(), false))
		}
		return emit(out, api.Success(map[string]any{"pruned": pruned,
			"notice": fmt.Sprintf("Removed %d expired installations. Their client signs in again as a new installation.", len(pruned))}))
	case "revoke":
		c, f, code, ok := serverConfig("server clients revoke", args, out, "client", "installation")
		if !ok || (f.client == "") == (f.installation == "") {
			return orUsage(out, code, ok, "Use server clients revoke --config FILE --client ID or --installation ID.")
		}
		if f.installation != "" {
			client, err := server.RevokeInstallation(c, f.installation)
			if err != nil {
				return emit(out, api.Failure("client.refused", err.Error(), false))
			}
			return emit(out, api.Success(map[string]any{"installation": f.installation, "client": client, "revoked": true,
				"notice": "Revoked this installation only. Other installations of the client keep working."}))
		}
		n, err := server.RevokeClient(c, f.client)
		if err != nil {
			return emit(out, api.Failure("client.refused", err.Error(), false))
		}
		return emit(out, api.Success(map[string]any{"client": f.client, "revoked": true, "installations": n,
			"notice": fmt.Sprintf("Revoked the client and every installation of it (%d). To revoke one, use --installation ID from server clients list.", n)}))
	case "role":
		c, f, code, ok := serverConfig("server clients role", args, out, "installation", "role")
		if !ok || f.installation == "" || f.role == "" {
			return orUsage(out, code, ok, "Use server clients role --config FILE --installation ID --role agent|droid.")
		}
		if err := server.SetInstallationRole(c, f.installation, f.role); err != nil {
			return emit(out, api.Failure("client.refused", err.Error(), false))
		}
		notice := "The installation is an agent again: it gets the ordinary tools on its next request."
		if f.role == server.RoleDroid {
			notice = "The installation is the droid: on its next request it gets droid_claim and droid_report and no ordinary write tool."
		}
		return emit(out, api.Success(map[string]any{"installation": f.installation, "role": f.role, "notice": notice}))
	case "set-scope":
		c, f, code, ok := serverConfig("server clients set-scope", args, out, "client", "installation", "scope", "signet")
		if !ok || (f.client == "") == (f.installation == "") || f.scope == "" {
			return orUsage(out, code, ok, "Use server clients set-scope --config FILE --client ID or --installation ID --scope read|read-write [--signet SLUG].")
		}
		if f.installation != "" {
			if err := server.SetInstallationScope(c, f.installation, f.signet, server.Scope(f.scope)); err != nil {
				return emit(out, api.Failure("client.refused", err.Error(), false))
			}
			return emit(out, api.Success(map[string]any{"installation": f.installation, "scope": f.scope, "signet": f.signet}))
		}
		if err := server.SetClientScope(c, f.client, f.signet, server.Scope(f.scope)); err != nil {
			return emit(out, api.Failure("client.refused", err.Error(), false))
		}
		return emit(out, api.Success(map[string]any{"client": f.client, "scope": f.scope, "signet": f.signet,
			"notice": "Changed every installation of the client. To change one, use --installation ID from server clients list."}))
	}
	return bad(out, serverUsage)
}

// printClients writes server clients list as text: one block per entry.
func printClients(out io.Writer, clients []server.ClientInfo) {
	if len(clients) == 0 {
		fmt.Fprintln(out, "No OAuth clients.")
	}
	for i, c := range clients {
		if i > 0 {
			fmt.Fprintln(out)
		}
		id := c.Installation
		if id == "" {
			id = c.ID
		}
		fmt.Fprintf(out, "%s  %s  %s (%s)\n", id, c.Status, c.Name, c.Kind)
		field := func(name, value string) {
			if value != "" {
				fmt.Fprintf(out, "  %-12s %s\n", name, value)
			}
		}
		stamp := func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		}
		var grants []string
		for _, slug := range slices.Sorted(maps.Keys(c.Grants)) {
			grants = append(grants, slug+"="+string(c.Grants[slug]))
		}
		if c.Installation != "" {
			field("client", c.ID)
		}
		field("label", c.Label)
		field("hint", c.Hint)
		field("registered", stamp(c.Registered))
		field("first seen", stamp(c.FirstSeen))
		field("last used", stamp(c.LastUsed))
		if c.Installation != "" {
			field("live tokens", fmt.Sprint(c.Tokens))
		}
		field("grants", strings.Join(grants, " "))
		field("redirects", strings.Join(c.RedirectURIs, " "))
	}
}

// orUsage returns a parse failure already emitted, or emits the usage.
func orUsage(out io.Writer, code int, parsed bool, usage string) int {
	if !parsed {
		return code
	}
	return bad(out, usage)
}

const upkeepUsage = "Use upkeep revert --config FILE [--signet SLUG] JOB: undo a droid job's changes; upkeep revert --requeue --config FILE [--signet SLUG] JOB...: withdraw link jobs' links and offer their records again at once; or upkeep changes --config FILE [--signet SLUG] --since TIME: list what the droid changed since an RFC 3339 time."

const chaincodeUsage = "Use chaincode import-bookmarks --config FILE [--signet SLUG] --bounty KIND:ID FILE: import a Netscape-format bookmark export without fetching."

// runChaincode serves `mandalore chaincode import-bookmarks`.
func runChaincode(args []string, out io.Writer) int {
	if len(args) == 0 || args[0] != "import-bookmarks" {
		return bad(out, chaincodeUsage)
	}
	c, f, code, ok := serverConfig("chaincode import-bookmarks", args[1:], out, "signet", "bounty", "label")
	if !ok || f.bounty == "" || f.label == "" {
		return orUsage(out, code, ok, chaincodeUsage)
	}
	file, err := os.Open(f.label)
	if err != nil {
		return bad(out, "Cannot open the bookmark file.")
	}
	defer file.Close()
	r, err := server.ImportBookmarks(c, f.signet, f.bounty, f.label, file, time.Now())
	if err != nil {
		return emit(out, api.Failure("chaincode.import_failed", err.Error(), false))
	}
	return emit(out, api.Success(r))
}

// runRequeue serves `mandalore upkeep revert --requeue JOB...` (#410).
// A job that fails stops the run; the failure names the jobs done, the
// one that failed and the command for the rest.
func runRequeue(c server.Config, f serverFlags, out io.Writer) int {
	jobs, err := server.RequeueJobs(c, f.signet, f.labels)
	var stopped *droid.RequeueError
	if errors.As(err, &stopped) {
		var done []string
		for _, j := range stopped.Done {
			done = append(done, j.JobID)
		}
		msg := fmt.Sprintf("Job %s failed and was left as it was: %v.", stopped.Failed, stopped.Err)
		if len(done) > 0 {
			msg = fmt.Sprintf("Reverted and requeued %d job(s) (%s); job %s failed and was left as it was: %v.", len(done), strings.Join(done, ", "), stopped.Failed, stopped.Err)
		}
		if len(stopped.NotStarted) > 0 {
			msg += " Not attempted: " + strings.Join(stopped.NotStarted, " ") + ". Rerun with only the failed and not-attempted IDs: mandalore upkeep revert --requeue --config FILE " + signetFlag(f.signet) + stopped.Failed + " " + strings.Join(stopped.NotStarted, " ") + "."
		} else {
			msg += " Rerun with only that ID: mandalore upkeep revert --requeue --config FILE " + signetFlag(f.signet) + stopped.Failed + "."
		}
		return emit(out, api.Failure("upkeep.revert_failed", msg, false))
	}
	if err != nil {
		return emit(out, api.Failure("upkeep.revert_failed", err.Error(), false))
	}
	links := 0
	for _, j := range jobs {
		for _, r := range j.Fixes {
			if !r.Already {
				links++
			}
		}
	}
	return emit(out, api.Success(map[string]any{"jobs": jobs,
		"notice": fmt.Sprintf("Withdrew %d link(s) from %d job(s); their records are offered to link jobs again at once.", links, len(jobs))}))
}

// signetFlag is --signet SLUG and a space, when one was given.
func signetFlag(slug string) string {
	if slug == "" {
		return ""
	}
	return "--signet " + slug + " "
}

// runUpkeep serves `mandalore upkeep revert`.
func runUpkeep(args []string, out, errout io.Writer) int {
	if len(args) > 0 && args[0] == "changes" {
		return runUpkeepChanges(args[1:], out, errout)
	}
	if len(args) == 0 || args[0] != "revert" {
		return bad(out, upkeepUsage)
	}
	c, f, code, ok := serverConfig("upkeep revert", args[1:], out, "signet", "label", "labels", "requeue")
	if ok && f.requeue {
		return runRequeue(c, f, out)
	}
	if !ok || f.label == "" {
		return orUsage(out, code, ok, upkeepUsage)
	}
	reverted, err := server.RevertJob(c, f.signet, f.label)
	if err != nil {
		return emit(out, api.Failure("upkeep.revert_failed", err.Error(), false))
	}
	left := 0
	for _, r := range reverted {
		if r.By == "" {
			left++
		}
	}
	return emit(out, api.Success(map[string]any{"job_id": f.label, "fixes": reverted,
		"notice": fmt.Sprintf("Reverted %d of the job's %d changes; %d were left as they are, each with a note saying why.", len(reverted)-left, len(reverted), left)}))
}

// runUpkeepChanges serves `mandalore upkeep changes` (#415): what the
// droid changed since a time, every page, as JSON.
func runUpkeepChanges(args []string, out, errout io.Writer) int {
	c, f, code, ok := serverConfig("upkeep changes", args, out, "signet", "since")
	if !ok || f.since == "" {
		return orUsage(out, code, ok, upkeepUsage)
	}
	since, err := time.Parse(time.RFC3339Nano, f.since)
	if err != nil {
		return bad(out, "--since must be an RFC 3339 time, such as 2026-12-01T00:00:00Z.")
	}
	var warnings sqlstore.Warnings
	changes, err := server.JobChanges(c, f.signet, since, &warnings)
	if err != nil {
		return report(out, errout, warnings, api.Failure("upkeep.changes_failed", err.Error(), false))
	}
	return report(out, errout, warnings, api.Success(map[string]any{"since": f.since, "changes": changes}))
}
