package memory

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/acoz-labs/mandalore/internal/searchindex"
	"github.com/acoz-labs/mandalore/internal/signetdb"
)

// To-do limits (docs/design/3.0/01-data-model.md, To-dos).
const (
	MaxTodoTitleBytes = 256
	MaxTodoNotesBytes = 4096
)

var todoStates = map[string]bool{"open": true, "done": true, "dropped": true}

// The queries a to-do save and read run. Each reads by an index
// (TestItemQueriesUseTheirIndexes checks the plans, and that each check
// fails without its index).
const (
	// sqlCurrentTodo reads a to-do's current version (todo_versions_by_todo).
	sqlCurrentTodo = `SELECT t.scope, v.version_id, v.title, v.notes, v.state, v.position FROM todos t
		JOIN todo_versions v ON v.todo_id = t.todo_id AND NOT EXISTS (SELECT 1 FROM todo_versions c WHERE c.parent_id = v.version_id)
		WHERE t.todo_id = ?`
	// sqlTodoNeighbour is a bounty's first or last current position,
	// optionally past one (todos_by_scope, todo_versions_by_todo); it takes
	// the aggregate and an extra condition.
	sqlTodoNeighbour = `SELECT %s FROM todos t
		JOIN todo_versions v ON v.todo_id = t.todo_id AND NOT EXISTS (SELECT 1 FROM todo_versions c WHERE c.parent_id = v.version_id)
		WHERE t.scope = ? AND t.todo_id <> ?%s`
	// sqlTodoVersionCount counts a to-do's versions (todo_versions_by_todo).
	sqlTodoVersionCount = "SELECT count(*) FROM todo_versions WHERE todo_id = ?"
)

// maxTodoPositionBytes bounds a to-do's position. Appending lengthens a
// position by one character per 18 or so to-dos (keyAfter), so a bounty holds
// thousands before placing at the end needs a move.
const maxTodoPositionBytes = 256

// keyAfter is a short position after a ("" for the start): the first
// digit of a that can rise, raised, with what follows dropped; a with a
// middle digit appended when every digit is the last.
func keyAfter(a string) string {
	for i := 0; i < len(a); i++ {
		if d := strings.IndexByte(positionDigits, a[i]); d < len(positionDigits)-1 {
			return a[:i] + string(positionDigits[d+1])
		}
	}
	return a + "i"
}

// keyBefore is a position before b ("" for the end): the first digit of b
// that can fall without leaving a trailing '0', lowered, with what follows
// dropped; between("", b) when none can.
func keyBefore(b string) string {
	if b == "" {
		return "i"
	}
	for i := 0; i < len(b); i++ {
		if d := strings.IndexByte(positionDigits, b[i]); d > 1 {
			return b[:i] + string(positionDigits[d-1])
		}
	}
	return between("", b)
}

// TodoWrite creates a to-do (Scope and Title, no TodoID) or changes one
// (TodoID and the BaseVersion read from get). Nil fields keep their value;
// Notes set to "" clears the notes. After places it: "" first, else after
// the named to-do of the same bounty; nil keeps its place, or puts a new
// one last.
type TodoWrite struct {
	TodoID      string  `json:"todo_id,omitempty"`
	Scope       *Scope  `json:"scope,omitempty"`
	BaseVersion string  `json:"base_version,omitempty"`
	Title       *string `json:"title,omitempty"`
	Notes       *string `json:"notes,omitempty"`
	State       *string `json:"state,omitempty"`
	After       *string `json:"after,omitempty"`
}

// TodoReceipt is a to-do save's result: the to-do at its new version.
type TodoReceipt struct {
	Todo
	Scope Scope `json:"scope"`
}

func checkTodoWrite(in TodoWrite) error {
	if in.TodoID == "" {
		if in.Scope == nil || in.Title == nil {
			return invalidInput("a new to-do needs scope (its bounty) and title")
		}
		if in.BaseVersion != "" {
			return invalidInput("a new to-do has no base_version")
		}
	} else {
		if in.Scope != nil {
			return invalidInput("a to-do keeps its bounty; omit scope when changing one")
		}
		if in.BaseVersion == "" {
			return invalidInput("changing a to-do needs its base_version from get")
		}
		if in.Title == nil && in.Notes == nil && in.State == nil && in.After == nil {
			return invalidInput("the save changes nothing: give a title, notes, state or after")
		}
	}
	if in.Title != nil {
		if err := checkText("title", *in.Title, MaxTodoTitleBytes); err != nil {
			return err
		}
	}
	if in.Notes != nil && *in.Notes != "" {
		if err := checkText("notes", *in.Notes, MaxTodoNotesBytes); err != nil {
			return err
		}
	}
	if in.State != nil && !todoStates[*in.State] {
		return invalidInput("state is open, done or dropped")
	}
	return nil
}

// SaveTodoIdempotent applies a to-do write once per key: a retry with the
// same input returns the first receipt, different input is
// ErrRequestMismatch.
func (s *Service) SaveTodoIdempotent(key string, in TodoWrite) (TodoReceipt, error) {
	var out TodoReceipt
	if s.store.db == nil {
		return out, errors.New("to-dos need a signet.db signet")
	}
	if err := checkTodoWrite(in); err != nil {
		return out, err
	}
	err := s.store.withLock(func() error {
		path, digest, err := s.intent(key, "todo", in)
		if err != nil {
			return err
		}
		var intent writeIntent
		err = s.store.readIntent(path, &intent)
		if err == nil {
			if intent.Digest != digest || intent.Todo == nil {
				return ErrRequestMismatch
			}
			out = *intent.Todo
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if out, err = s.saveTodo(in); err != nil {
			return err
		}
		return s.store.writeIntent(path, "todo", writeIntent{Digest: digest, Todo: &out})
	})
	return out, err
}

// currentTodo reads a to-do's current version and its bounty.
func currentTodo(q querier, todoID string) (Todo, Scope, error) {
	var t Todo
	var key string
	var notes sql.NullString
	err := q.QueryRowContext(bg, sqlCurrentTodo, todoID).Scan(&key, &t.VersionID, &t.Title, &notes, &t.State, &t.Position)
	if errors.Is(err, sql.ErrNoRows) {
		return t, Scope{}, invalidInput("no to-do has the ID %q", todoID)
	}
	if err != nil {
		return t, Scope{}, err
	}
	scope, err := parseScope(key)
	t.TodoID, t.Notes = todoID, ptr(notes)
	return t, scope, err
}

// todoPositionAfter is a position just after the bounty's to-do after
// ("" for first), or last when after is nil, skipping self. A to-do
// already in that place keeps cur, its position.
func todoPositionAfter(q querier, scope Scope, after *string, self, cur string) (string, error) {
	neighbour := func(aggregate, cond string, args ...any) (string, error) {
		var p sql.NullString
		err := q.QueryRowContext(bg, fmt.Sprintf(sqlTodoNeighbour, aggregate, cond), append([]any{scopeKey(scope), self}, args...)...).Scan(&p)
		return p.String, err
	}
	switch {
	case after == nil:
		last, err := neighbour("max(v.position)", "")
		return keyAfter(last), err
	case *after == "":
		first, err := neighbour("min(v.position)", "")
		if cur != "" && (first == "" || cur < first) {
			return cur, err
		}
		return keyBefore(first), err
	}
	ref, refScope, err := currentTodo(q, *after)
	if err != nil || refScope != scope || *after == self {
		return "", invalidInput("after names no other to-do of this bounty")
	}
	next, err := neighbour("min(v.position)", " AND v.position > ?", ref.Position)
	if cur != "" && cur > ref.Position && (next == "" || cur < next) {
		return cur, err
	}
	return between(ref.Position, next), err
}

// saveTodo applies a to-do write under the writer lock and records one
// write; the to-do's search piece and item ID change in the same
// transaction.
func (s *Service) saveTodo(in TodoWrite) (TodoReceipt, error) {
	b := s.store.db
	tx, err := b.writing()
	if err != nil {
		return TodoReceipt{}, err
	}
	var cur Todo
	var scope Scope
	var parent any
	if in.TodoID == "" {
		scope = *in.Scope
		if scope.Kind != "project" && scope.Kind != "account" && scope.Kind != "task" {
			return TodoReceipt{}, invalidInput("a to-do belongs to a bounty: scope kind is project, account or task")
		}
		if err := s.validateScope(scope); err != nil {
			return TodoReceipt{}, inputError(err.Error())
		}
		cur = Todo{TodoID: signetdb.NewID("todo"), State: "open"}
	} else {
		if cur, scope, err = currentTodo(tx, in.TodoID); err != nil {
			return TodoReceipt{}, err
		}
		if cur.VersionID != in.BaseVersion {
			return TodoReceipt{}, &StaleTodoError{Current: cur}
		}
		parent = cur.VersionID
	}
	next := cur
	if in.Title != nil {
		next.Title = *in.Title
	}
	if in.Notes != nil {
		next.Notes = in.Notes
		if *in.Notes == "" {
			next.Notes = nil
		}
	}
	if in.State != nil {
		next.State = *in.State
	}
	if in.TodoID == "" || in.After != nil {
		if next.Position, err = todoPositionAfter(tx, scope, in.After, cur.TodoID, cur.Position); err != nil {
			return TodoReceipt{}, err
		}
		if len(next.Position) > maxTodoPositionBytes {
			return TodoReceipt{}, invalidInput("the to-do's position grew past %d characters; place it elsewhere", maxTodoPositionBytes)
		}
	}
	if in.TodoID != "" && next.Title == cur.Title && equalPtr(next.Notes, cur.Notes) && next.State == cur.State && next.Position == cur.Position {
		return TodoReceipt{}, invalidInput("the save changes nothing")
	}
	if err := b.record(tx, s.author, s.writeTime()); err != nil {
		return TodoReceipt{}, err
	}
	if in.TodoID == "" {
		if err := ensureScope(tx, scope); err != nil {
			return TodoReceipt{}, err
		}
		if _, err := tx.ExecContext(bg, "INSERT INTO todos (todo_id, scope, created_write) VALUES (?, ?, ?)", next.TodoID, scopeKey(scope), tx.WriteID); err != nil {
			return TodoReceipt{}, err
		}
		if err := itemID(tx, next.TodoID, "todo"); err != nil {
			return TodoReceipt{}, err
		}
	}
	next.VersionID = signetdb.NewID("tv")
	if _, err := tx.ExecContext(bg, `INSERT INTO todo_versions (version_id, todo_id, parent_id, title, notes, state, position, write_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, next.VersionID, next.TodoID, parent, next.Title, textPtr(next.Notes), next.State, next.Position, tx.WriteID); err != nil {
		return TodoReceipt{}, err
	}
	if err := searchindex.IndexTodo(bg, tx, next.TodoID); err != nil {
		return TodoReceipt{}, err
	}
	return TodoReceipt{Todo: next, Scope: scope}, nil
}

// TodoVersion is one version of a to-do, with its provenance.
type TodoVersion struct {
	Todo
	ParentID *string    `json:"parent_id,omitempty"`
	Write    Authorship `json:"authorship"`
	At       string     `json:"at"`
}

// TodoView is a to-do for get: its bounty, current version and history,
// newest first, paged.
type TodoView struct {
	TodoID       string        `json:"todo_id"`
	Scope        Scope         `json:"scope"`
	Current      Todo          `json:"current"`
	Versions     []TodoVersion `json:"versions"`
	VersionCount int           `json:"version_count"`
}

// GetTodo reads a to-do with up to limit versions from offset.
func (s *Service) GetTodo(todoID string, offset, limit int) (TodoView, error) {
	if s.store.db == nil {
		return TodoView{}, errors.New("to-dos need a signet.db signet")
	}
	return readTx(s.store.db, func(q querier) (TodoView, error) {
		cur, scope, err := currentTodo(q, todoID)
		if err != nil {
			return TodoView{}, err
		}
		out := TodoView{TodoID: todoID, Scope: scope, Current: cur, Versions: []TodoVersion{}}
		if err := q.QueryRowContext(bg, sqlTodoVersionCount, todoID).Scan(&out.VersionCount); err != nil {
			return out, err
		}
		rows, err := q.QueryContext(bg, `SELECT v.version_id, v.parent_id, v.title, v.notes, v.state, v.position, v.write_id
			FROM todo_versions v JOIN writes w ON w.write_id = v.write_id WHERE v.todo_id = ? ORDER BY w.rowid DESC LIMIT ? OFFSET ?`, todoID, limit, offset)
		if err != nil {
			return out, err
		}
		var writeIDs []string
		for rows.Next() {
			var v TodoVersion
			var parent, notes sql.NullString
			var writeID string
			if err := rows.Scan(&v.VersionID, &parent, &v.Title, &notes, &v.State, &v.Position, &writeID); err != nil {
				rows.Close()
				return out, err
			}
			v.TodoID, v.ParentID, v.Notes = todoID, ptr(parent), ptr(notes)
			out.Versions = append(out.Versions, v)
			writeIDs = append(writeIDs, writeID)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		for i, id := range writeIDs {
			w, err := loadWritesWhere(q, "write_id = ?", id)
			if err != nil {
				return out, err
			}
			out.Versions[i].Write = w[id].authorship()
			out.Versions[i].At = formatNanos(w[id].at)
		}
		return out, nil
	})
}
