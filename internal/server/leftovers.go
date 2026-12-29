package server

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/acoz-labs/mandalore/internal/serverdb"
	"github.com/acoz-labs/mandalore/internal/sqlstore"
	"github.com/acoz-labs/mandalore/internal/upkeep"
)

// taskLeftover tells of a database file that was replaced beside its old
// write-ahead log, and removes the copies past their age (#506).
const taskLeftover = "leftover log"

// whose names a role's database in messages: server.db, upkeep.db or a
// signet's slug.
func whose(role string) string {
	if role == roleServer || role == roleUpkeep {
		return role
	}
	return "signet " + role + "'s database"
}

// keepLeftovers copies what a crash left beside every database, before any
// is opened.
func (s *Server) keepLeftovers() {
	s.leftovers = map[string]*sqlstore.Leftover{}
	keep := func(role, path string) {
		l := sqlstore.NewLeftover(path, s.config.leftRecord(role), s.started)
		s.leftovers[role] = l
		for _, line := range l.Keep() {
			s.log.Printf("%s: %s", whose(role), line)
		}
		if notice := s.leftoverNotice(role); notice != "" {
			s.log.Printf("warning: %s", notice)
		}
	}
	keep(roleServer, s.config.ServerDB())
	keep(roleUpkeep, s.config.UpkeepDB())
	for _, sc := range s.config.Signets {
		keep(sc.Slug, sc.Database)
	}
}

// leftRecord is where the server records which files belong together: role
// is roleServer, roleUpkeep or a signet's slug.
func (c Config) leftRecord(role string) string {
	switch role {
	case roleServer:
		return filepath.Join(c.StateDir, "leftover-server.json")
	case roleUpkeep:
		return filepath.Join(c.StateDir, "leftover-upkeep.json")
	}
	return filepath.Join(c.StateDir, "leftover-signet-"+role+".json")
}

func (s *Server) logLeftover(role string, err error) {
	if err != nil {
		s.log.Printf("%s: cannot record which files belong together", whose(role))
	}
}

// opening runs just before a database's first open.
func (s *Server) opening(role string) { s.logLeftover(role, s.leftovers[role].Opening()) }

// leftoverRefused records what a refused start knows of each database file
// that was replaced under it, whether the guard found that or the start failed
// for a reason of the new file's own.
func (s *Server) leftoverRefused(err error) {
	if err == nil {
		return
	}
	var e *changedAtStart
	errors.As(err, &e)
	for role, l := range s.leftovers {
		found := e != nil && e.role == role && e.database
		s.logLeftover(role, l.Refused(found, found && e.wal))
	}
}

// leftoverArmed records a database's files once their check is armed, or
// that the database file changed before it was.
func (s *Server) leftoverArmed(d liveDB, err error) {
	role := d.role
	if role == roleSignet {
		role = d.scope
	}
	l := s.leftovers[role]
	if d.db.Armed() {
		s.logLeftover(role, l.Armed())
	} else if _, database, wal := changeCause("", err); database != "" {
		s.logLeftover(role, l.Refused(true, wal))
	}
}

// leftoverNotice is what to tell about role's database, or "". It holds no
// path.
func (s *Server) leftoverNotice(role string) string {
	r := s.leftovers[role].Standing(s.now())
	if r == nil {
		return ""
	}
	const minute = "2006-01-02 15:04 UTC"
	var b strings.Builder
	fmt.Fprintf(&b, "%s was replaced beside its old write-ahead log, found by the start of %s. ", whose(role), r.At.Format(minute))
	switch {
	case r.Copy:
		fmt.Fprintf(&b, "A copy of that log is kept until %s. It goes only with the replaced file, whose file number (ls -i) was %d, and never with the one in use.", r.Until.Format(minute), r.Inode)
	case r.Empty:
		fmt.Fprintf(&b, "That log held nothing, so the replaced file, whose file number (ls -i) was %d, goes back alone.", r.Inode)
	default:
		fmt.Fprintf(&b, "No copy of that log could be kept, so saves may be lost. The replaced file's number (ls -i) was %d.", r.Inode)
	}
	if r.NewFile {
		b.WriteString(" The replacing file is kept too, as it was before the start: a copy of it put back alone, without any -wal, is exactly that file.")
	}
	if r.NoNewFile {
		b.WriteString(" The replacing file couldn't be copied before the start opened it.")
	}
	if r.Earlier > 0 {
		fmt.Fprintf(&b, " Earlier replacements still kept: %d.", r.Earlier)
	}
	b.WriteString(` If nobody meant to replace it, see "A database replaced beside its old write-ahead log" in docs/server.md.`)
	return b.String()
}

// leftoverHealth is the leftover log task for one scope's databases.
func (s *Server) leftoverHealth(roles ...string) *upkeep.Result {
	var notices []string
	for _, role := range roles {
		s.leftovers[role].Expire(s.now())
		if n := s.leftoverNotice(role); n != "" {
			notices = append(notices, n)
		}
	}
	if len(notices) > 0 {
		return &upkeep.Result{State: serverdb.HealthWarn, Message: strings.Join(notices, " ")}
	}
	return &upkeep.Result{State: serverdb.HealthOK, Message: "no database is known to have been replaced beside its old write-ahead log"}
}
