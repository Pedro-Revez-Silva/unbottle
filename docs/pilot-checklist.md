# Live provider and company pilot

This is the remaining live acceptance procedure. Local fixtures exercise Unbottle's
implementation; they do not verify a WorkOS environment, a GitHub installation or the
intended deployment host. Record each case as **not run**, **pass** or **fail**, with
the build/commit, time, tested role and evidence. Do not put tokens, cookies, private
keys or company repository contents in the record.

Use a separate Unbottle WorkOS environment and disposable repositories until access,
revocation and recovery have passed. WorkOS configuration is intentionally a separate
operator step. [Security configuration](security.md) and [self-hosting](self-hosting.md)
list the callback URLs, webhook subscriptions and recovery requirements.

## Record before starting

- Deployment URL, immutable application image ID and source commit.
- WorkOS environment/application identifiers and approved organization bindings.
- GitHub OAuth App client ID and scopes for basic proxy mode; optionally the
  GitHub App name/ID, selected installation repositories and capabilities for bot mode.
- Two organizations and at least two test people with different repository rights;
  include a non-member and a member without a GitHub link.
- Lease/recheck settings, webhook delivery mode and any shortened fixture settings.
- Storage location/encryption, private object-store exposure, backup destination,
  recovery-secret custody and the most recent restore evidence.

Use normal provider screens or supported APIs for administrative actions. Never
inspect browser authentication internals or paste credentials into a report.

## Identity and inherited permissions

1. Incomplete or conflicting WorkOS configuration refuses startup. No hosted request
   can enter development mode or use GitHub sign-in around WorkOS.
2. A configured active organization member can sign in. Without a GitHub link they
   see no GitHub-authority repository. Company sign-in alone gives no content access.
3. Link that person's own GitHub account. Only repositories their account can read
   appear. Direct REST/MCP/media/event requests to the other tenant remain denied,
   including when that GitHub account can access the other tenant's GitHub repo.
4. A non-member, inactive member and member of an unconfigured organization cannot
   enter that workspace. A second WorkOS account with the same email gains nothing.
5. A second browser cannot consume the first browser's callback. A consumed callback
   cannot be replayed. Linking cannot finish under a replaced session.
6. Switch workspace or account in one tab. Other open tabs discard the previous
   identity's repository data. Sign-out has the same effect.

## Native authority and bot transport

7. Use the repository access screen as an existing repository administrator to
   explicitly select native authority. A reader, writer or tenant administrator
   without repository-admin access cannot take over an inherited repository.
8. Grant a same-tenant active member read/write/admin in turn; verify the corresponding
   allowed and denied actions through UI and API. No grant can target another tenant;
   the last repository administrator cannot accidentally remove their own recovery path.
9. A granted WorkOS member without linked GitHub can review in a native repository.
   Removing their grant ends access to direct content, open views and pending dispatch.
10. Explicitly enable bot transport on a linked test repository. Save reviews as that
    unlinked person, interrupt delivery, restart and recover. Remote copies identify
    the real Unbottle reviewer while the remote actor is the configured bot. A bot
    credential alone never grants a human access.
11. Bot copies must not count as independent human GitHub approvals. Verify native
    verdicts survive incoming pulls and retries, and that GitHub still enforces its
    protected-branch requirements when it executes a merge.
12. Change transport policy with work already queued: the saved actor/destination must
    remain explicit and cannot be silently redirected. Revoke the actor before retry;
    delivery must remain blocked. Check publication, comments, replies, edits/deletes,
    thread resolution and submitted review snapshots for duplicates and correct order.

## Revocation and outages

13. With browser and API-token sessions active, remove the WorkOS membership. Signed
    revocation ends access; an already-open view clears. Repeat with webhook delivery
    disabled and verify revalidation covers the missed event. Check queued bot/user work.
14. Revoke a WorkOS session. Verify it ends without revoking an unrelated user's session.
15. Revoke GitHub repository access. Verify inherited repository access and queued user
    delivery end after the documented refresh/cache bounds. Local authority follows its
    local grant policy, rather than silently switching between authorities.
16. Make GitHub unavailable only to the disposable Unbottle deployment. Previously
    verified access works within the configured lease and displays a warning. New or
    expired access remains denied. Saved work survives reload and restart; recovery
    copies each operation once. Observe real rate-limit and invalid-placement responses.
17. Make WorkOS unavailable. An identity never verified gets no access; verified access
    expires at the independent identity lease. Failures do not renew verification time.
    If shortening settings to test expiry, record both test and production values.

## Upgrade, repository identity, audit and recovery

18. Restore a pre-upgrade test copy into a new isolated deployment. Confirm old data is
    quarantined. Verify tenant ownership and original numeric GitHub repository ID before
    explicit adoption; users claim old accounts only after proving both identities.
    Review history, drafts, progress and queued actors retain their stable ownership.
19. Rename a GitHub test repository, then reuse its old name. Verify the original numeric
    repository ID/source is followed and no retained data is fetched or posted into the
    replacement repository. A deliberate ID mismatch blocks transport and access.
20. Export audit records as a tenant administrator. Check another tenant cannot be
    exported. Archive and prune a synthetic old range with the offline operator command;
    tampered/incomplete/wrong-scope archives must not permit deletion. Runtime audit
    UPDATE/DELETE remains refused, and new events survive pruning.
21. Run a cold encrypted backup including database, pinned source mirrors and media.
    Restore to new volumes; verify the original instance remains untouched. Wrong keys,
    damaged backups and existing-volume targets must fail without replacing data.
22. Restore a SQLite snapshot and a Litestream replica separately, then sign in and read
    the known review, walkthrough and media. Before startup, run
    `unbottle-server prepare-recovery --confirm-restored-copy` on the stopped restored
    volume. Review local grant changes since the backup. Confirm external revocation is rechecked
    before access is reopened and external operations after the restore point reconcile
    without duplicates. Record the observed recovery point and unsynced-work loss window.
23. Verify HTTPS cookies, loopback/private service ports, non-root runtime, health/logging,
    deployed restart/upgrade, private bucket access, host storage encryption and recovery
    key availability. Only encrypted backups leave the host. Exercise the published CI
    build and preserve its run URL for the exact pilot commit.

## Hosted Git repositories

These cases apply to native repository hosting. GitHub-specific cases above are
not prerequisites for a hosted-only deployment, but identity, grants, revocation
and recovery still apply.

24. A WorkOS member without GitHub creates a hosted repository and an API token.
    Through the actual HTTPS proxy, clone the empty repository and push initial
    and feature branches. A reader can clone/fetch but cannot push. Another
    tenant, a member without a grant and a revoked token cannot read it.
25. Protect the initialized default branch. Direct pushes, disallowed force or
    deletion, and bundle uploads cannot bypass the rule. A stale branch-delete
    request cannot delete newly pushed work. Verify atomic multi-ref behavior.
26. Create a PR, review it as another member and merge the exact reviewed head.
    A fresh clone contains the merge. A new head invalidates required approvals;
    a moved expected base, conflict or unresolved required thread blocks merging.
27. Revoke access or let the identity lease expire during an upload. The completed
    request must not update refs. Record effective proxy body/time limits rather
    than assuming the server's limits apply at the edge.
28. Restore a consistent database and repository-storage backup to new volumes.
    Confirm Git history, merged PRs, discussion and branch policy agree. Review
    grant/policy changes since the recovery point and revalidate provider freshness
    before reopening access.

Company data can be enabled after the applicable cases pass and the remaining
limitations are recorded. Further GitHub repository/social parity and alternate
versioning remain future platform work; see [hosting limits](repository-hosting.md).
