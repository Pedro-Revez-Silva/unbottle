package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/auth"
)

// repositoryReadContext supports the OAuth-only proxy mode. The person who explicitly
// connected a repository (created_by) authorizes its background reads. We never search
// for another member's credentials, fall back from a failed bot, or use this identity for
// outgoing changes. Each reader still passes their own normal request access checks.
func (s *Server) repositoryReadContext(ctx context.Context, repo Repo) (context.Context, error) {
	if _, request := auth.FromContext(ctx); request || repo.GitHubOwner == "" || s.Bot != nil || s.Auth == nil || s.Auth.CurrentMode() == auth.ModeDev {
		return ctx, nil
	}
	var owner int64
	var authority string
	if err := s.DB.QueryRowContext(ctx, `SELECT created_by, authority FROM repos WHERE id=? AND tenant_id=?`, repo.ID, repo.TenantID).Scan(&owner, &authority); err != nil {
		return ctx, err
	}
	if owner == 0 {
		return ctx, errors.New("this repository has no bot or explicit account connection for background reads; a connected member can still refresh it manually")
	}
	id, err := s.Auth.ActorIdentity(ctx, owner, repo.TenantID)
	if err != nil {
		return ctx, fmt.Errorf("cannot verify the repository connection's workspace membership: %w", err)
	}
	if id.GH == nil || id.GHStale || id.User.GitHubID == 0 {
		return ctx, errors.New("the account that connected this repository needs to reconnect GitHub")
	}
	// Background reads must reach GitHub anyway. Require a live permission answer, rather
	// than using an outage lease or an in-memory permission cache to choose credentials.
	meta, _, err := s.githubRepo(ctx, id, repo.GitHubOwner, repo.GitHubRepo)
	if err != nil {
		return ctx, err
	}
	if meta.ID == 0 || parsePerm(meta.Permission) < permRead {
		s.storeGrant(ctx, id, repo, permNone)
		s.perms.dropRepo(id.User.ID, repo.ID)
		return ctx, errors.New("the account that connected this repository no longer has GitHub read access")
	}
	if authority == "local" && s.localGrant(ctx, id, repo) < permRead {
		return ctx, errors.New("the account that connected this repository no longer has Unbottle read access")
	}
	// verifyRepoIdentity, called before integration work, will compare meta.ID with the
	// stored immutable identity again and follow valid renames before using a git remote.
	return auth.WithIdentity(ctx, id), nil
}
