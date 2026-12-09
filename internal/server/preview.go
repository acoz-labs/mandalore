package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/acoz-labs/mandalore/internal/holotable/board"
	"github.com/acoz-labs/mandalore/internal/memory"
)

// The record preview (#419): GET /p/<puck>/records/<record-id> answers the
// owner's page with what a board's record link shows, as JSON the page
// renders as text. It needs the owner's session (signed out, a bare 401,
// never the sign-in page), reads the record only in the puck's own signet
// (another signet's record is 404, as a missing one), and sends no CORS
// headers; the host and Origin checks every page path gets run before it
// (Server.ServeHTTP). It is under /p/, the prefix the web firewall
// already allows.

// PreviewView is the preview's answer: the record's view, each citation
// with its chain-code page link, which marks the cited range.
type PreviewView struct {
	memory.RecordView
	CitationLinks map[string]string `json:"citation_links,omitempty"`
}

func (s *Server) recordPreview(w http.ResponseWriter, r *http.Request, session *ownerSession, puckID, recordID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if session == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !board.IsRecordID(recordID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	g, err := s.findPuck(puckID)
	switch {
	case errors.Is(err, errDuplicatePuck):
		http.Error(w, "this puck ID is in more than one signet this server serves", http.StatusConflict)
		return
	case err != nil:
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	case g == nil:
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	view, err := g.memory.RecordView(recordID)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	out := PreviewView{RecordView: view}
	status := http.StatusOK
	switch view.State {
	case "missing":
		status = http.StatusNotFound
		out.Notes = []string{memory.NoteNotPresent}
	case "withdrawn":
		out.Notes = []string{memory.NoteWithdrawn}
	}
	for _, h := range view.Heads {
		for _, c := range h.Citations.Citations {
			if out.CitationLinks == nil {
				out.CitationLinks = map[string]string{}
			}
			out.CitationLinks[c.CitationID] = "/c/" + c.ChaincodeID + "?cit=" + url.QueryEscape(c.CitationID)
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Security-Policy", filePolicy)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
