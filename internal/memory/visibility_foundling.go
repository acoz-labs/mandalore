package memory

import "errors"

var ErrVisibilityWithheld = errors.New("foundling promotion is withheld; inspect and explicitly resolve the existing record visibility before promoting this origin")

func visibilityWithheld(state string) bool {
	return state != "visible" && state != "content-conflict"
}

// Called by the foundling verification callback while putSourced holds the writer
// lock and before either source or revision is published. Registration IDs and
// pins are intentionally not the identity: relinking unchanged source bytes at
// the same portable source/path must not evade a withdrawal. This is an exact
// origin check, not semantic duplicate detection or a ban on manual learning.
func (s *Store) checkFoundlingVisibility(recordID string, origin *ExternalOrigin) error {
	if s.Signet.Version == 1 {
		return nil
	}
	if s.db != nil {
		return s.checkOriginCitations(recordID, origin)
	}
	records, err := s.revisions()
	if err != nil {
		return err
	}
	states, err := s.validateGraphState(records, nil)
	if err != nil {
		return err
	}
	if recordID != "" && visibilityWithheld(states[recordID].State) {
		return ErrVisibilityWithheld
	}
	seenSources := map[string]bool{}
	for _, r := range records {
		if !visibilityWithheld(states[r.RecordID].State) {
			continue
		}
		for _, id := range r.Evidence.SourceRefs {
			if seenSources[id] {
				continue
			}
			seenSources[id] = true
			var source Source
			if err := s.readSource(id, &source); err != nil {
				return err
			}
			o := source.ExternalOrigin
			if o != nil && sameOrigin(*o, *origin) {
				return ErrVisibilityWithheld
			}
		}
	}
	return nil
}

// checkOriginCitations is checkFoundlingVisibility on a SQLite signet. It
// reads only the records that cite the promoted content hash, plus the
// target record, by index, and validates their histories; the whole graph
// is validated by the database check (#320).
func (s *Store) checkOriginCitations(recordID string, origin *ExternalOrigin) error {
	h, cites, err := s.db.promotionCandidates(recordID, origin.ContentSHA256)
	if err != nil {
		return err
	}
	states, err := s.historyStates(h.revisions, h.events, h.moves, nil)
	if err != nil {
		return err
	}
	if recordID != "" && visibilityWithheld(states[recordID].State) {
		return ErrVisibilityWithheld
	}
	for _, c := range cites {
		o := c.origin
		if visibilityWithheld(states[c.recordID].State) && sameOrigin(o, *origin) {
			return ErrVisibilityWithheld
		}
	}
	return nil
}

// sameOrigin reports whether two origins name the same content: a 2.x
// foundling's source and path, or an adopted item's source and external
// ID, with the same hash.
func sameOrigin(a, b ExternalOrigin) bool {
	if a.ContentSHA256 != b.ContentSHA256 {
		return false
	}
	if a.AdoptedItemID != "" || b.AdoptedItemID != "" {
		return a.AdoptionSourceID == b.AdoptionSourceID && a.AdoptedExternalID == b.AdoptedExternalID
	}
	return a.SourceIdentity == b.SourceIdentity && a.RelativeLocator == b.RelativeLocator
}
