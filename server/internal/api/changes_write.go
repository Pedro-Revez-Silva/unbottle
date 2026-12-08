package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
	"github.com/Pedro-Revez-Silva/unbottle/server/internal/changes"
)

func (s *Server) changeIdempotent(ctx context.Context, q execer, repo Repo, uid int64, key, hash string) (*labReplay, error) {
	var h, resp string
	var status int
	err := q.QueryRowContext(ctx, `SELECT request_hash, status, response FROM change_idempotency WHERE repo_id=? AND user_id=? AND key=?`, repo.ID, uid, key).Scan(&h, &status, &resp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	case h != hash:
		return nil, errReason(409, "idempotency_mismatch", nil, "idempotency key %q was already used for a different request", key)
	}
	return &labReplay{status: status, body: []byte(resp)}, nil
}

func errStaleHead(ch changeRow, expected string) error {
	return errReason(409, "stale_head", map[string]any{"currentHead": ch.Head}, "the change's head moved; expected %s, now %s", expected, ch.Head)
}

func errChangeClosed(ch changeRow) error {
	return errReason(409, "change_closed", map[string]any{"state": ch.State, "landedCommit": ch.LandedCommit, "head": ch.Head}, "change %s is %s", ch.ID, ch.State)
}

func errNotOwner(ch changeRow) error {
	return errReason(403, "not_owner", nil, "only the owner of change %s can edit it", ch.ID)
}

func editReason(err error) error {
	var ee *changes.EditError
	if !errors.As(err, &ee) {
		return err
	}
	extra := map[string]any{}
	if ee.Path != "" {
		extra["paths"] = []string{ee.Path}
	}
	return errReason(400, ee.Reason, extra, "%s", ee.Msg)
}

func decodeChangeOps(in []labOp, resolutions bool) ([]changes.Op, error) {
	noun := "a save"
	if resolutions {
		noun = "resolutions"
	}
	if len(in) > changeMaxOps || len(in) == 0 && !resolutions {
		return nil, errReason(400, "invalid_input", nil, "%s needs 1 to %d operations", noun, changeMaxOps)
	}
	ops := make([]changes.Op, 0, len(in))
	for i, op := range in {
		if err := changes.CheckPath(op.Path); err != nil {
			return nil, editReason(err)
		}
		switch op.Op {
		case "put":
			var b []byte
			switch {
			case op.Content != nil && op.ContentBase64 == nil:
				b = []byte(*op.Content)
			case op.ContentBase64 != nil && op.Content == nil:
				var err error
				if b, err = base64.StdEncoding.DecodeString(*op.ContentBase64); err != nil {
					return nil, errReason(400, "invalid_input", nil, "operation %d: contentBase64 is not valid base64", i+1)
				}
			default:
				return nil, errReason(400, "invalid_input", nil, "operation %d: give exactly one of content or contentBase64", i+1)
			}
			if len(b) > changeMaxFileBytes {
				return nil, errReason(413, "too_large", map[string]any{"paths": []string{op.Path}, "limit": changeMaxFileBytes}, "%s is larger than %d bytes", op.Path, changeMaxFileBytes)
			}
			mode := changes.KeepMode
			switch op.Mode {
			case "":
			case "file":
				mode = changes.ModeFile
			case "executable":
				mode = changes.ModeExecutable
			default:
				return nil, errReason(400, "unsupported_mode", map[string]any{"paths": []string{op.Path}}, "mode %q is not supported (use file or executable)", op.Mode)
			}
			ops = append(ops, changes.Op{Path: op.Path, Content: b, Mode: mode})
		case "delete":
			if op.Mode != "" || op.Content != nil || op.ContentBase64 != nil {
				return nil, errReason(400, "invalid_input", nil, "operation %d: delete takes only a path", i+1)
			}
			ops = append(ops, changes.Op{Path: op.Path, Delete: true})
		default:
			return nil, errReason(400, "invalid_input", nil, "operation %d: op must be put or delete", i+1)
		}
	}
	return ops, nil
}

func opPaths(ops []changes.Op) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, op.Path)
	}
	return out
}

func (s *Server) personSignature(ctx context.Context, uid int64, when time.Time) changes.Signature {
	var login, name string
	s.DB.QueryRowContext(ctx, `SELECT login, name FROM users WHERE id=?`, uid).Scan(&login, &name)
	shown := strings.TrimSpace(name)
	if shown == "" || strings.Contains(shown, "@") {
		shown = displayHandle(auth.User{ID: uid, Login: login, Name: name})
	}
	return changes.Signature{Name: shown, Email: fmt.Sprintf("user-%d@users.noreply.unbottle", uid), When: when}
}

func (s *Server) publishChanges(repo Repo) {
	s.Events.Publish(Event{Type: "changes", Tenant: repo.TenantID, Repo: repo.ID})
}

func (s *Server) createChange(w http.ResponseWriter, r *http.Request) error {
	c, err := s.changeAccess(r, permWrite)
	if err != nil {
		return err
	}
	var in struct {
		Target      string `json:"target"`
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := changeDecode(w, r, 64<<10, &in); err != nil {
		return err
	}
	if err := checkTitle(in.Title, in.Description); err != nil {
		return err
	}
	ctx := r.Context()
	m, err := s.mirror(c.repo)
	if err != nil {
		return err
	}
	if in.Target == "" {
		in.Target = s.defaultBranch(ctx, c.repo, m)
	}
	if !validRefName(ctx, "refs/heads/", in.Target) {
		return errReason(400, "invalid_input", nil, "invalid target branch %q", in.Target)
	}
	st, err := s.changeStore(ctx, c.eng, c.repo, true)
	if err != nil {
		return err
	}
	tip, err := st.Tip(ctx, in.Target)
	if errors.Is(err, changes.ErrNotFound) {
		return errReason(404, "target_not_found", nil, "branch %s doesn't exist in %s", in.Target, c.repo.Name)
	}
	if err != nil {
		return err
	}
	if ctx, err = s.reverifyWriter(ctx); err != nil {
		return err
	}
	id, now := newLabID("ch_"), labNow()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return withReason(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO changes(id, tenant_id, repo_id, target, owner_id, title, description, state, base, head, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?, 'open', ?,?,?,?)`, id, c.repo.TenantID, c.repo.ID, in.Target, c.uid, in.Title, in.Description, tip, tip, now, now); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "change.created", changeAuditTarget(c.repo), map[string]any{"change": id, "target": in.Target, "base": tip})
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changeStage(ctx, "create-committed")
	s.publishChanges(c.repo)
	ch, err := loadChange(ctx, s.DB, c.repo, id)
	if err != nil {
		return committedCreateFailed(id, err)
	}
	out, err := s.changeWithStatus(ctx, st, c, ch)
	if err != nil {
		return committedCreateFailed(id, err)
	}
	return writeJSON(w, http.StatusCreated, out)
}

func committedCreateFailed(id string, err error) error {
	return fmt.Errorf("change %s was created, but reading it back failed: %v", id, err)
}

type changeSaveIn struct {
	Repo           string  `json:"repo,omitempty"`
	Change         string  `json:"change,omitempty"`
	ExpectedHead   string  `json:"expectedHead"`
	IdempotencyKey string  `json:"idempotencyKey"`
	Message        string  `json:"message"`
	Operations     []labOp `json:"operations"`
}

type changeSyncIn struct {
	Repo           string  `json:"repo,omitempty"`
	Change         string  `json:"change,omitempty"`
	ExpectedHead   string  `json:"expectedHead"`
	IdempotencyKey string  `json:"idempotencyKey"`
	ExpectedTip    string  `json:"expectedTip,omitempty"`
	Resolutions    []labOp `json:"resolutions"`
}

type changeWriteOut struct {
	Change       changeOut `json:"change"`
	PreviousHead string    `json:"previousHead"`
	Synced       *bool     `json:"synced,omitempty"`
	Replayed     bool      `json:"replayed"`
}

type ownerWrite struct {
	route, key, expected string
	body                 any
	replayFirst          bool
}

func changeDecode(w http.ResponseWriter, r *http.Request, n int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, n))
	dec.DisallowUnknownFields()
	tooLarge := func(err error) bool {
		var mb *http.MaxBytesError
		return errors.As(err, &mb)
	}
	if err := dec.Decode(v); err != nil {
		switch {
		case tooLarge(err):
			return errReason(413, "too_large", map[string]any{"limit": n}, "the request is larger than %d bytes", n)
		case errors.Is(err, io.EOF):
			return errReason(400, "invalid_input", nil, "a JSON body is required")
		}
		return errReason(400, "invalid_input", nil, "invalid JSON: %v", err)
	}
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case tooLarge(err):
		return errReason(413, "too_large", map[string]any{"limit": n}, "the request is larger than %d bytes", n)
	}
	return errReason(400, "invalid_input", nil, "the body must be a single JSON object")
}

func bodyNamesURL(r *http.Request, repo, change *string) error {
	if *repo != "" && *repo != r.PathValue("repo") || *change != "" && *change != r.PathValue("change") {
		return errReason(400, "invalid_input", nil, "repo and change in the body must match the URL")
	}
	*repo, *change = "", ""
	return nil
}

func (s *Server) errLanding(c changeCtx, ch changeRow) error {
	msg := fmt.Sprintf("change %s is being landed; wait for the land to finish", ch.ID)
	if c.eng.landingNow(c.repo, ch.Target, ch.ID) {
		return errReason(409, "landing", nil, "%s", msg)
	}
	s.nudgeLands(c.eng, c.repo, ch.Target)
	return errReason(409, "landing", map[string]any{"retryAfter": landRetryAfterSeconds}, "%s; send the same request again after %d second(s)", msg, landRetryAfterSeconds)
}

func (s *Server) beginOwnerWrite(w http.ResponseWriter, r *http.Request, decode func() (ownerWrite, error)) (changeCtx, *changes.Store, changeRow, string, bool, error) {
	c, st, ch, err := s.openChange(r, permWrite)
	if err != nil {
		return c, st, ch, "", false, err
	}
	if ch.Owner != c.uid {
		return c, st, ch, "", false, errNotOwner(ch)
	}
	wr, err := decode()
	if err != nil {
		return c, st, ch, "", false, err
	}
	if !validIdemKey(wr.key) {
		return c, st, ch, "", false, errReason(400, "invalid_input", nil, "idempotencyKey is required: 1-%d of A-Z a-z 0-9 . _ : -", labMaxIdempotencyKB)
	}
	hash := labRequestHash(wr.route, ch.ID, wr.body)
	if ch.State == "open" && ch.Head == wr.expected && ch.Landing == "" {
		if !wr.replayFirst {
			return c, st, ch, hash, false, nil
		}
		rp, err := s.changeIdempotent(r.Context(), s.DB, c.repo, c.uid, wr.key, hash)
		switch {
		case err != nil:
			return c, st, ch, hash, false, err
		case rp != nil:
			return c, st, ch, hash, true, writeReplay(w, rp)
		}
		return c, st, ch, hash, false, nil
	}
	return c, st, ch, hash, true, s.ownerWriteRefused(r.Context(), w, c, ch, wr.key, hash, wr.expected)
}

func (s *Server) ownerWriteRefused(ctx context.Context, w http.ResponseWriter, c changeCtx, ch changeRow, key, hash, expected string) error {
	rp, err := s.changeIdempotent(ctx, s.DB, c.repo, c.uid, key, hash)
	switch {
	case err != nil:
		return err
	case rp != nil:
		return writeReplay(w, rp)
	case ch.Owner != c.uid:
		return errNotOwner(ch)
	case ch.State != "open":
		return errChangeClosed(ch)
	case ch.Head != expected:
		return errStaleHead(ch, expected)
	case ch.Landing != "":
		return s.errLanding(c, ch)
	}
	return errStaleHead(ch, expected)
}

type headMove struct {
	key, hash, expected string
	newHead, newBase    string
	touched             []string
	audit               string
	auditDetail         map[string]any
	status              *changeStatus
	synced              *bool
}

func (s *Server) headMoveRefused(ctx context.Context, w http.ResponseWriter, c changeCtx, id string, mv headMove) error {
	cur, err := loadChange(ctx, s.DB, c.repo, id)
	if err != nil {
		return err
	}
	return s.ownerWriteRefused(ctx, w, c, cur, mv.key, mv.hash, mv.expected)
}

func (s *Server) commitHeadMove(ctx context.Context, w http.ResponseWriter, c changeCtx, ch changeRow, mv headMove) error {
	now := labNow()
	next := ch
	next.Head, next.Base, next.Saves, next.UpdatedAt = mv.newHead, mv.newBase, ch.Saves+1, now
	out := changeWriteOut{Change: changeView(ctx, s.DB, c.repo, c.uid, next), PreviousHead: mv.expected, Synced: mv.synced}
	out.Change.Status = mv.status
	touched, err := json.Marshal(mv.touched)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return withReason(err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE changes SET head=?, base=?, saves=saves+1, updated_at=? WHERE id=? AND repo_id=? AND head=? AND state='open' AND owner_id=? AND landing=''`,
		mv.newHead, mv.newBase, now, ch.ID, c.repo.ID, mv.expected, c.uid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		tx.Rollback()
		return s.headMoveRefused(ctx, w, c, ch.ID, mv)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO change_paths(change_id, repo_id, target, path) SELECT ?, ?, ?, value FROM json_each(?)`,
		ch.ID, ch.RepoID, ch.Target, string(touched)); err != nil {
		return err
	}
	if out.Change.Status != nil {
		if out.Change.Status.Overlaps, out.Change.Status.OverlapsTruncated, err = s.changeOverlaps(ctx, tx, c.repo, next); err != nil {
			return err
		}
	}
	if mv.audit != "" {
		s.auditTx(ctx, tx, mv.audit, changeAuditTarget(c.repo), mv.auditDetail)
	}
	if err := s.rememberWrite(ctx, tx, c, mv.key, mv.hash, http.StatusCreated, out); err != nil {
		tx.Rollback()
		if strings.Contains(err.Error(), "UNIQUE") {
			return s.headMoveRefused(ctx, w, c, ch.ID, mv)
		}
		return err
	}
	if err := s.changeStage(ctx, "before-commit"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, out)
}

func (s *Server) rememberWrite(ctx context.Context, tx *sql.Tx, c changeCtx, key, hash string, status int, out any) error {
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO change_idempotency(repo_id, user_id, key, request_hash, status, response, created_at) VALUES(?,?,?,?,?,?,?)`,
		c.repo.ID, c.uid, key, hash, status, string(b), labNow())
	return err
}

func (s *Server) saveChange(w http.ResponseWriter, r *http.Request) error {
	var in changeSaveIn
	c, st, ch, hash, done, err := s.beginOwnerWrite(w, r, func() (ownerWrite, error) {
		if err := changeDecode(w, r, changeMaxRequestBytes, &in); err != nil {
			return ownerWrite{}, err
		}
		if len(in.Message) > labMaxMessage {
			return ownerWrite{}, errReason(400, "invalid_input", nil, "message is at most %d bytes", labMaxMessage)
		}
		if in.Operations == nil {
			in.Operations = []labOp{}
		}
		if err := bodyNamesURL(r, &in.Repo, &in.Change); err != nil {
			return ownerWrite{}, err
		}
		return ownerWrite{route: "change.save", key: in.IdempotencyKey, expected: in.ExpectedHead, body: in}, nil
	})
	if err != nil || done {
		return err
	}
	ops, err := decodeChangeOps(in.Operations, false)
	if err != nil {
		return err
	}
	ctx := r.Context()
	headTree, err := st.TreeOf(ctx, ch.Head)
	if err != nil {
		return err
	}
	tree, err := st.Apply(ctx, headTree, ops, false)
	if err != nil {
		return editReason(err)
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		msg = "Save"
	}
	who := s.personSignature(ctx, ch.Owner, time.Now())
	head, err := st.Write("commit", changes.CommitObject(tree, []string{ch.Head}, who, who, msg))
	if err != nil {
		return err
	}
	if err := s.changeStage(ctx, "objects-written"); err != nil {
		return err
	}
	next := ch
	next.Head = head
	status, err := s.mergeStatus(ctx, st, c.repo, next)
	if err != nil {
		return err
	}
	return s.commitHeadMove(ctx, w, c, ch, headMove{key: in.IdempotencyKey, hash: hash, expected: in.ExpectedHead, newHead: head, newBase: ch.Base,
		touched: opPaths(ops), status: status})
}

func (s *Server) rememberNoopSync(ctx context.Context, w http.ResponseWriter, c changeCtx, st *changes.Store, ch changeRow, key, hash string) error {
	status, err := s.computeStatus(ctx, st, c.repo, ch)
	if err != nil {
		return err
	}
	synced := false
	out := changeWriteOut{Change: changeView(ctx, s.DB, c.repo, c.uid, ch), PreviousHead: ch.Head, Synced: &synced}
	out.Change.Status = status
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.stillWriter(ctx, tx, c.repo, permWrite); err != nil {
		return withReason(err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM changes WHERE id=? AND head=? AND base=? AND state='open' AND owner_id=? AND landing=''`,
		ch.ID, ch.Head, ch.Base, c.uid).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		tx.Rollback()
		return s.headMoveRefused(ctx, w, c, ch.ID, headMove{key: key, hash: hash, expected: ch.Head})
	}
	if err := s.rememberWrite(ctx, tx, c, key, hash, http.StatusOK, out); err != nil {
		tx.Rollback()
		if strings.Contains(err.Error(), "UNIQUE") {
			return s.headMoveRefused(ctx, w, c, ch.ID, headMove{key: key, hash: hash, expected: ch.Head})
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return ok(w, out)
}

func (s *Server) syncChange(w http.ResponseWriter, r *http.Request) error {
	var in changeSyncIn
	c, st, ch, hash, done, err := s.beginOwnerWrite(w, r, func() (ownerWrite, error) {
		if err := changeDecode(w, r, changeMaxRequestBytes, &in); err != nil {
			return ownerWrite{}, err
		}
		if in.Resolutions == nil {
			in.Resolutions = []labOp{}
		}
		if err := bodyNamesURL(r, &in.Repo, &in.Change); err != nil {
			return ownerWrite{}, err
		}
		return ownerWrite{route: "change.sync", key: in.IdempotencyKey, expected: in.ExpectedHead, body: in, replayFirst: true}, nil
	})
	if err != nil || done {
		return err
	}
	resolutions, err := decodeChangeOps(in.Resolutions, true)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tip, err := st.Tip(ctx, ch.Target)
	if errors.Is(err, changes.ErrNotFound) {
		return errReason(409, "target_not_found", nil, "branch %s doesn't exist", ch.Target)
	}
	if err != nil {
		return err
	}
	if in.ExpectedTip != "" && in.ExpectedTip != tip {
		return errReason(409, "target_moved", map[string]any{"tip": tip}, "%s moved to %.12s, not %.12s; look at the conflicts again", ch.Target, tip, in.ExpectedTip)
	}
	if tip == ch.Base {
		if len(resolutions) > 0 {
			return errReason(400, "invalid_input", nil, "%s is already based on the tip of %s; there is nothing to resolve", ch.ID, ch.Target)
		}
		return s.rememberNoopSync(ctx, w, c, st, ch, in.IdempotencyKey, hash)
	}
	res, err := st.Merge(ctx, ch.Base, tip, ch.Head, changeMaxOps)
	if err != nil {
		return err
	}
	tree := res.Tree
	if !res.Clean {
		if res.Truncated {
			return errReason(409, "conflict", map[string]any{"conflicts": res.Conflicts, "conflictsTruncated": true},
				"more than %d paths conflict with %s, more than one sync can resolve", changeMaxOps, ch.Target)
		}
		resolved := map[string]bool{}
		for _, op := range resolutions {
			resolved[op.Path] = true
		}
		var unresolved []string
		for _, p := range res.Conflicts {
			if !resolved[p] {
				unresolved = append(unresolved, p)
			}
		}
		if len(unresolved) > 0 {
			return errReason(409, "conflict", map[string]any{"conflicts": res.Conflicts, "unresolved": unresolved},
				"%d path(s) conflict with %s and %d have no resolution", len(res.Conflicts), ch.Target, len(unresolved))
		}
		if tree, err = st.Apply(ctx, res.Tree, resolutions, true); err != nil {
			return editReason(err)
		}
	} else if len(resolutions) > 0 {
		return errReason(400, "invalid_input", nil, "nothing conflicts with %s; save edits separately", ch.Target)
	}
	when := time.Now()
	who := s.personSignature(ctx, ch.Owner, when)
	msg := fmt.Sprintf("Sync with %s at %.12s", ch.Target, tip)
	head, err := st.Write("commit", changes.CommitObject(tree, []string{ch.Head, tip}, who, who, msg))
	if err != nil {
		return err
	}
	next := ch
	next.Head, next.Base = head, tip
	status, err := s.mergeStatus(ctx, st, c.repo, next)
	if err != nil {
		return err
	}
	synced := true
	return s.commitHeadMove(ctx, w, c, ch, headMove{key: in.IdempotencyKey, hash: hash, expected: in.ExpectedHead, newHead: head, newBase: tip,
		touched: opPaths(resolutions), status: status, synced: &synced, audit: "change.synced",
		auditDetail: map[string]any{"change": ch.ID, "target": ch.Target, "from": ch.Base, "to": tip, "head": head, "resolved": len(resolutions)}})
}

func (s *Server) abandonChange(w http.ResponseWriter, r *http.Request) error {
	c, _, ch, err := s.openChange(r, permWrite)
	if err != nil {
		return err
	}
	if ch.Owner != c.uid && c.perm < permAdmin {
		return errReason(403, "not_owner", nil, "only the owner of %s or an administrator of %s can abandon it", ch.ID, c.repo.Name)
	}
	switch ch.State {
	case "abandoned":
		return ok(w, changeView(r.Context(), s.DB, c.repo, c.uid, ch))
	case "landed":
		return errChangeClosed(ch)
	}
	if ch.Landing != "" && !c.eng.landingNow(c.repo, ch.Target, ch.ID) {
		return s.errLanding(c, ch)
	}
	ctx, err := s.reverifyWriter(r.Context())
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	level, err := s.stillWriter(ctx, tx, c.repo, permWrite)
	if err != nil {
		return withReason(err)
	}
	cur, err := loadChange(ctx, tx, c.repo, ch.ID)
	if err != nil {
		return err
	}
	switch {
	case cur.Owner != c.uid && level < permAdmin:
		return errReason(403, "not_owner", nil, "only the owner of %s or an administrator of %s can abandon it", ch.ID, c.repo.Name)
	case cur.State != "open":
		return errChangeClosed(cur)
	case cur.Landing != "":
		return s.errLanding(c, cur)
	}
	now := labNow()
	if _, err := tx.ExecContext(ctx, `UPDATE changes SET state='abandoned', closed_at=?, updated_at=? WHERE id=? AND state='open'`, now, now, cur.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM change_paths WHERE change_id=?`, cur.ID); err != nil {
		return err
	}
	s.auditTx(ctx, tx, "change.abandoned", changeAuditTarget(c.repo), map[string]any{"change": cur.ID, "target": cur.Target, "head": cur.Head, "owner": cur.Owner})
	review, err := s.endReview(ctx, tx, cur.ID, "closed", "")
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if review != 0 {
		unlock := s.refLock.lock(c.repo.ID)
		s.dropReviewRef(ctx, c.repo, cur.ID)
		unlock()
		s.Events.Publish(Event{Type: "pr", PR: review})
	}
	s.publishChanges(c.repo)
	cur.State, cur.ClosedAt, cur.UpdatedAt = "abandoned", now, now
	return ok(w, changeView(ctx, s.DB, c.repo, c.uid, cur))
}
