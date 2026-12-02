package memory

import (
	"database/sql"
	"strings"

	"github.com/acoz-labs/mandalore/internal/searchindex"
)

// TodoHit is a to-do search found, at its current version.
type TodoHit struct {
	TodoID string  `json:"todo_id"`
	Scope  Scope   `json:"scope"`
	Title  string  `json:"title"`
	Notes  *string `json:"notes,omitempty"`
	State  string  `json:"state"`
}

// AttachmentHit is a piece of attachment text search found.
type AttachmentHit struct {
	AttachmentID string `json:"attachment_id"`
	Scope        Scope  `json:"scope"`
	Where        string `json:"where"` // the attachment's name and the piece's heading path
	Text         string `json:"text"`
}

func searchFilter(class string, scope *Scope, limit int) searchindex.Filter {
	f := searchindex.Filter{Classes: []string{class}, Limit: limit}
	if scope == nil || scope.Kind == "signet" {
		f.AllScopes = true
	} else {
		f.Scopes = []string{scopeKey(*scope)}
	}
	return f
}

// clip cuts a hit's text to 512 bytes at a rune boundary.
func clip(text string) string {
	if len(text) <= 512 {
		return text
	}
	cut := 512
	for cut > 0 && (text[cut]&0xC0) == 0x80 {
		cut--
	}
	return text[:cut] + "…"
}

// SearchTodos finds to-dos by keyword, in one scope or every one, in the
// given states (all when none).
func (s *Service) SearchTodos(query string, scope *Scope, states []string, limit int) ([]TodoHit, error) {
	out := []TodoHit{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]TodoHit, error) {
		f := searchFilter(searchindex.ClassTodo, scope, limit)
		f.Kinds = states
		hits, err := searchindex.Keyword(bg, q, query, f)
		if err != nil {
			return out, err
		}
		for _, h := range hits {
			t, sc, err := currentTodo(q, h.OwnerID)
			if err != nil {
				return out, err
			}
			out = append(out, TodoHit{TodoID: t.TodoID, Scope: sc, Title: t.Title, Notes: t.Notes, State: t.State})
		}
		return out, nil
	})
}

// ListTodos lists to-dos in position order, in one scope or every one,
// in the given states (all when none): search's todo class with no query.
func (s *Service) ListTodos(_ string, scope *Scope, states []string, limit int) ([]TodoHit, error) {
	out := []TodoHit{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]TodoHit, error) {
		where, args := "1", []any{}
		if scope != nil && scope.Kind != "signet" {
			where, args = "t.scope = ?", append(args, scopeKey(*scope))
		}
		if len(states) > 0 {
			where += " AND v.state IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(states)), ", ") + ")"
			for _, st := range states {
				args = append(args, st)
			}
		}
		rows, err := q.QueryContext(bg, `SELECT t.todo_id, t.scope, v.title, v.notes, v.state FROM todos t
			JOIN todo_versions v ON v.todo_id = t.todo_id AND NOT EXISTS (SELECT 1 FROM todo_versions c WHERE c.parent_id = v.version_id)
			WHERE `+where+` ORDER BY t.scope, v.position, t.todo_id LIMIT ?`, append(args, limit)...)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		for rows.Next() {
			var h TodoHit
			var key string
			var notes sql.NullString
			if err := rows.Scan(&h.TodoID, &key, &h.Title, &notes, &h.State); err != nil {
				return out, err
			}
			if h.Scope, err = parseScope(key); err != nil {
				return out, err
			}
			h.Notes = ptr(notes)
			out = append(out, h)
		}
		return out, rows.Err()
	})
}

// SearchAttachments finds pieces of attachment text by keyword, in one
// scope or every one.
func (s *Service) SearchAttachments(query string, scope *Scope, limit int) ([]AttachmentHit, error) {
	out := []AttachmentHit{}
	if s.store.db == nil {
		return out, nil
	}
	return readTx(s.store.db, func(q querier) ([]AttachmentHit, error) {
		// Ask for more pieces than files, then keep each file's best, so one
		// long file doesn't fill the list.
		hits, err := searchindex.Keyword(bg, q, query, searchFilter(searchindex.ClassAttachment, scope, limit*4))
		if err != nil {
			return out, err
		}
		seen := map[string]bool{}
		for _, h := range hits {
			if seen[h.OwnerID] || len(out) == limit {
				continue
			}
			seen[h.OwnerID] = true
			var hit AttachmentHit
			var key string
			if err := q.QueryRowContext(bg, "SELECT summary, body, scope FROM search_items WHERE item_id = ?", h.ItemID).Scan(&hit.Where, &hit.Text, &key); err != nil {
				return out, err
			}
			if hit.Scope, err = parseScope(key); err != nil {
				return out, err
			}
			hit.AttachmentID, hit.Text = h.OwnerID, clip(hit.Text)
			out = append(out, hit)
		}
		return out, nil
	})
}
