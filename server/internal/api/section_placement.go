package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
)

func (s *Server) placeInSection(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	prID, err := s.mediaPR(r, mid)
	if err != nil {
		return err
	}
	var in struct {
		SectionID int64 `json:"sectionId"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.SectionID <= 0 {
		return errf(400, "sectionId must name a section in this PR's walkthrough")
	}
	var kind, afterKey, beforeKey string
	err = s.DB.QueryRowContext(r.Context(), `SELECT kind, object_key, before_key FROM media WHERE id=? AND pr_id=?`, mid, prID).Scan(&kind, &afterKey, &beforeKey)
	if errors.Is(err, sql.ErrNoRows) {
		return errf(404, "not found")
	}
	if err != nil {
		return err
	}
	switch kind {
	case "diagram":
	case "compare":
		still, err := s.comparisonIsStill(r.Context(), beforeKey, afterKey)
		if err != nil {
			return err
		}
		if !still {
			return errf(422, "only comparisons of still PNG, JPEG or WebP images can be placed in a walkthrough section")
		}
	default:
		return errf(422, "only diagrams and before/after image comparisons can be placed in a walkthrough section")
	}
	placed, err := s.saveSectionPlacement(r.Context(), prID, mid, in.SectionID, kind, afterKey, beforeKey)
	if err != nil {
		return err
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	return ok(w, placed)
}

func (s *Server) saveSectionPlacement(ctx context.Context, prID, mid, sectionID int64, kind, afterKey, beforeKey string) (SectionPlacement, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return SectionPlacement{}, err
	}
	defer tx.Rollback()
	var found int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sections WHERE id=? AND pr_id=?`, sectionID, prID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return SectionPlacement{}, errf(409, "that section is no longer in this PR's walkthrough; reload the walkthrough and choose a section")
	}
	if err != nil {
		return SectionPlacement{}, err
	}
	var was sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT section_id FROM media_section_placements WHERE media_id=?`, mid).Scan(&was)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return SectionPlacement{}, err
	case !was.Valid:
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_section_placements WHERE media_id=?`, mid); err != nil {
			return SectionPlacement{}, err
		}
	case was.Int64 != sectionID:
		return SectionPlacement{}, errf(409, "this is already placed in another walkthrough section; remove it from that section first")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO media_section_placements(media_id, section_id, position)
		SELECT id, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM media_section_placements WHERE section_id=?)
		FROM media WHERE id=? AND pr_id=? AND kind=? AND object_key=? AND before_key=?
		ON CONFLICT(media_id) DO NOTHING`, sectionID, sectionID, mid, prID, kind, afterKey, beforeKey); err != nil {
		return SectionPlacement{}, err
	}
	var placed SectionPlacement
	err = tx.QueryRowContext(ctx, `SELECT sp.section_id, sp.position FROM media_section_placements sp JOIN media m ON m.id=sp.media_id WHERE sp.media_id=? AND m.pr_id=?`, mid, prID).
		Scan(&placed.SectionID, &placed.Position)
	if errors.Is(err, sql.ErrNoRows) {
		return SectionPlacement{}, errf(404, "not found")
	}
	if err != nil {
		return SectionPlacement{}, err
	}
	return placed, tx.Commit()
}

func (s *Server) unplaceFromSection(w http.ResponseWriter, r *http.Request) error {
	mid, err := pathID(r, "mid")
	if err != nil {
		return err
	}
	prID, err := s.mediaPR(r, mid)
	if err != nil {
		return err
	}
	seen, err := strconv.ParseInt(r.URL.Query().Get("sectionId"), 10, 64)
	if err != nil || seen < 0 {
		return errf(400, "sectionId must be the section it was seen in, or 0 when its section was removed")
	}
	section := sql.NullInt64{Int64: seen, Valid: seen > 0}
	res, err := s.DB.ExecContext(r.Context(), `DELETE FROM media_section_placements WHERE section_id IS ? AND media_id IN (SELECT id FROM media WHERE id=? AND pr_id=?)`, section, mid, prID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var other int
		if err := s.DB.QueryRowContext(r.Context(), `SELECT 1 FROM media_section_placements WHERE media_id=?`, mid).Scan(&other); err == nil {
			return errf(409, "its section placement changed since it was loaded; reload the media list and try again")
		}
	}
	s.Events.Publish(Event{Type: "media", PR: prID})
	w.WriteHeader(http.StatusNoContent)
	return nil
}
