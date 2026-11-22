# Unbottle as the home for development work

Unbottle is intended to own the review workflow for humans and agents. A review
must remain usable when GitHub is slow, rate limited, or unavailable. GitHub is
initially the code host and an external copy of selected review records. Its
availability must not determine whether Unbottle can save a comment or review.

The product has three phases: a better pull-request review experience, a Git
repository platform with GitHub integration, and a centralized versioning model
for continuous work by humans and agents. Ordinary repositories use Git; the
opt-in [Continuous Lab](continuous-lab.md) is the first bounded experimental
implementation of the phase-three workflow. A production replacement engine
and distributed architecture are not yet selected.

This document defines the intended contract and stages. The implemented surface,
configuration, and remaining limits belong in the README, testing guide, and
backlog; a stage described here is not a claim that it has shipped.

## Ownership and durability

Unbottle IDs identify PRs, comments, reviews, and their relationships. A GitHub
number or URL is an integration mapping, not the identity of the local record.
The server stores review records in SQLite, source history in Git mirrors, and
media in its configured object store or local media directory.

A successful save means the server has committed the review action locally.
For an action that needs mirroring, that same transaction must record the work
needed to synchronize it. A process crash between the local save and an outgoing
request must not lose the obligation to synchronize.

Draft line comments stay private to their author until submission. Submitting a
review records the verdict, body, reviewed revision, and included comments as
one local operation. Later changes to a comment or PR head must not silently
change the meaning of a review that has already been submitted.

The browser still needs a connection to the Unbottle server. Continuing through a
GitHub outage is a server capability; it does not imply browser offline support.

## Synchronization is a separate operation

GitHub delivery runs outside the request that saves review work. The durable
queue retains the originating actor, operation identity, target revision, and
the information needed to replay that specific action. User actions must never
silently become actions by an installation or service account. A repository may
explicitly select bot delivery; the saved job then records that transport choice
alongside the originating local user. Changing the policy must not redirect an
already saved operation to another actor or destination.

Synchronization must preserve ordering where actions depend on each other:
publishing a PR precedes its comments, creating a thread precedes its replies,
and an edit or deletion follows the creation it affects. Independent resources
can progress when one operation is blocked.

A timeout is an unknown outcome. Before repeating a non-idempotent operation,
the integration must reconcile its stable operation identity against the remote
system. Retrying blindly can duplicate comments, reviews, or PRs. Authentication,
permission, validation, and conflict failures need visible states; transient
failures need attempts bounded in duration, backoff between retries, and
continued recovery after restart. Pending work does not expire because an
external service remains unavailable.

Webhooks reduce delay but are not the only recovery mechanism. Periodic
reconciliation must find changes missed during an outage or restart. Incoming
data must not overwrite local work awaiting delivery or resurrect a locally
deleted comment. When two systems have incompatible edits, preserve local work
and expose the conflict or the documented precedence rule.

The UI and agent interfaces must distinguish a local save from remote delivery.
Users need to see pending work, a blocked operation and its reason, and when
information from the external system was last refreshed. Old CI or merge
information must not appear to be a fresh successful check.

## Identity, tenants, and repository authorization

Tenant isolation is a prerequisite for internal testing with company data.
WorkOS supplies application identity and organization membership. An Unbottle
tenant corresponds to a WorkOS organization approved by the operator. Joining
an arbitrary organization, sharing an email domain, or being the first person
to sign in must never grant access to existing repositories.

Each person has a stable local user identity linked to their WorkOS subject.
Connecting GitHub is a separate, authenticated operation that verifies the
GitHub account's numeric ID. Email addresses and mutable GitHub logins are not
proof that two accounts belong to the same person.

Basic GitHub proxy mode uses one OAuth authorization per user, with `repo` and
`read:org` scopes. The user browses their accessible repositories and explicitly
connects selected repositories to a workspace; it does not import their whole
account on sign-in. Without a configured App/bot, each connected repository keeps
the connecting local user as its background reader. That identity must still be
an active member with live GitHub read permission, plus a local grant if native
authority was selected. Background reads never choose an arbitrary member's
credentials. Each outgoing action remains tied to its original author.

An account can exist without a GitHub connection. WorkOS authentication methods
are independent of the code host. Repositories initially inherit GitHub
permissions, but the authorization model must identify that source explicitly
so a later repository can use Unbottle's own access rules without replacing
users or review identities.

Repository access requires all three conditions: active membership in the
selected tenant, repository ownership by that tenant, and sufficient permission
from the repository's configured authority. GitHub authority verifies that
person's own GitHub permission; native authority checks an explicit local grant.
A tenant administrator can
administer the workspace without automatically seeing every repository. A
service account's ability to fetch a repository does not confer access to users.
Unlinked repositories need an explicit local access policy; they cannot become
shared with everyone merely because GitHub cannot authorize them.

The server must enforce the same boundary for the browser, CLI, MCP, media and
derived assets, live events, lists, direct object lookups, and synchronization
controls. Client-side filtering is insufficient. Background work carries an
explicit scope. Outgoing actions retain a stable originating user and tenant,
and must stop if that actor's authority has been revoked before delivery.

Resource identity must survive names changing or being reused. Caches and Git
mirror storage need distinct stable repository identities across tenants,
including repositories migrated from older layouts. A linked repository also
needs its immutable external repository ID: permission on a replacement object
at the same GitHub path must not authorize the old repository's retained data.
Identity mismatches must stop access and synchronization until resolved.

Revocation must win over an older in-flight verification response. Membership
updates need ordering and a local version check, not just a recent request
timestamp. Browser identity changes must clear cached company views in other
open tabs; server denial alone does not remove already rendered data.

Sessions and API tokens carry tenant context and remain subject to local
revocation. Identity linking, membership changes, repository grants, and
sensitive actions need audit records without tokens or repository contents.
Existing records require an explicit operator migration into a tenant; they
must not be assigned to the first new account.

## Access while an external provider is unavailable

A GitHub outage must not invalidate an otherwise valid Unbottle session solely
because a GitHub access token needs refreshing. Remote credentials can be
refreshed when synchronization needs them. Authentication, tenant membership,
and repository permission are separate decisions, each with its own validity.

Previously verified repository access must survive a server restart within an
explicit, documented lease. A transient failure and a definitive denial are
different events. Unknown or expired access cannot gain an outage exception;
a definitive denial or local revocation invalidates the grant. WorkOS membership
and session changes also need bounded revalidation and revocation processing,
including recovery when a webhook is missed.

Revocations made only on an unreachable external system cannot be detected
immediately. The configured lease therefore bounds an intentional delay, rather
than promising both indefinite outage access and immediate remote revocation.
The UI must distinguish stored authorization from a fresh verification. A new
provider failure must not extend the original verification time.

Independent repository roles can make local policy authoritative when GitHub
becomes an optional integration. That transition requires an explicit action by
an existing repository administrator, not an outage fallback that silently
broadens access. Native grants apply only to active members of the same tenant;
removing a grant must affect open views and queued work. A repository must retain
at least one administrator who can manage its grants.

The delivery policy may use an integration bot for external copies instead of
each user's external token. Unbottle must still retain the real
author, the authorization decision, and an audit record locally. The bot's
credentials authorize transport to an external host; they do not authorize
people to read or modify Unbottle data. Native authorization and bot transport are
independent choices. A locally authorized reviewer does not need a GitHub link
when a bot transports the review. Personal provider state, such as a person's
GitHub viewed files, cannot be attributed to that person by using a bot token.
Bot copies of reviews preserve the native verdict as attributed content; they
must not pretend to be independent human approvals satisfying GitHub's branch
protection. [A bot that also opened the external PR cannot approve its own PR](https://docs.github.com/en/pull-requests/how-tos/review-pull-requests/approving-a-pull-request-with-required-reviews).
External merge requirements remain enforced by GitHub while it executes merges.

Reading progress and the last reviewed revision belong to stable local users,
not mutable provider logins. A provider rename, disconnect or login reuse must
not transfer that state to another person. Account migration retains the stable
owner and resolves duplicate state conservatively.

## Code-changing operations

The initial durable-review milestone keeps GitHub-backed merges, suggestion
commits, and branch updates as live operations. They must check the expected
revision and applicable branch protection when executed. A queued review does
not authorize a later merge of a different head.

Repository hosting will move these operations into Unbottle with explicit
permissions, protected refs, audit records, and recovery behavior. External
mirrors then receive code changes through synchronization, with conflicts and
divergence visible to users.

## Stages toward an independent platform

### Phase one: the review experience

Unbottle owns the PR review record and offers fast diffs, walkthroughs,
attachments, discussions and agent interfaces. Local saves, recoverable outgoing
work, periodic reconciliation and sync feedback make reviewing independent of
GitHub availability within the configured access leases. This phase is built;
automated synthetic coverage does not replace live, manual trial acceptance.

Tenant isolation, WorkOS identity, account linking, revocation, audit and
repository permissions are foundations for every phase, not a later optional
stage. Deployments still need the live-provider and recovery acceptance gates.

### Phase two: the Git repository platform

Developers should be able to do their normal repository work from Unbottle:
create and administer repositories, browse files and history, clone, fetch,
push, manage branches and access, review, protect integration targets and merge.
Unbottle-hosted repositories must work without a GitHub account. GitHub-linked
repositories retain an explicit source-of-truth policy; adding hosting must not
silently turn a GitHub mirror into a separately writable copy.

The first hosting milestone is code/history browsing, authenticated Git smart
HTTP, native branch administration and protected native PR merges. It is not a
claim of complete GitHub feature parity. The backlog records the implementation
and acceptance state of each part.

GitHub remains an integration and a community surface. Subsequent phase-two
work includes maintaining external repository copies, repository metadata,
stars and relevant community interactions from Unbottle. Issues and project
management need an explicit supported scope rather than an implicit promise to
reproduce all GitHub features. Permissions, source authority, divergence and
transport identities must remain visible and audited.

Repository identity belongs to Unbottle. Revision responses identify the
versioning backend explicitly; a Git object ID describes a Git revision, not
the permanent identity of a review or logical change. Existing GitHub mappings,
comments, walkthroughs and review anchors must survive later migration.

### Phase three: continuous, centralized versioning

The intended workflow coordinates concurrent humans and agents through an
authoritative service. Clients request the content they need and save work
without requiring a manual stage/commit/push cycle. Isolated and explicitly
shared workspaces provide a live view of work and deliberate dependencies on
other changes. Streaming updates do not automatically inject unfinished edits
into every other agent's working state.

Separate these concepts:

- **Workspace:** an evolving view of repository content and selected changes.
- **Logical change:** a stable intent and discussion identity, with successive
  revisions and dependencies, independent of branch names.
- **Revision:** immutable content and ancestry. An acknowledged save is already
  durable even when the revision is private, speculative or rejected.
- **Candidate:** an immutable combination of changes chosen for integration.
- **Evidence:** checks, approvals and policy decisions attached to the exact
  candidate, including relevant configuration and dependencies.
- **Release:** an authorized promotion of a candidate and an artifact built
  from that content, with provenance and a recoverable previous release.

New edits may arrive while a candidate is being validated. They create new
revisions; they must not change the candidate or inherit unrelated successful
checks. Individually passing changes do not prove their combination works.
Integration must validate combined content and account for semantic dependencies,
not only edits that touch the same file. Concurrent writes and promotion require
expected-version checks rather than silently accepting the last writer.

Promotion changes acceptance and deployment eligibility, not whether acknowledged
work was saved. Repository policy decides the necessary checks and human or
agent approvals. Recorded evidence provides bounded confidence, not a proof of
arbitrary program correctness. Retention of abandoned work is a separate,
explicit policy from acceptance and backups.

The long-term storage engine and client protocol remain design work. The first
Continuous Lab POC uses local content-addressed files and transactional SQLite
metadata, with immutable snapshots and server-run declarative checks. It does
not execute repository code or establish distributed scale. Evaluate concrete
backends against these capabilities before selecting a production engine.
[Changes](changes.md) are the first Git-based slice of this phase: agents
create, edit and land changes through the server without a clone, with a
merge and overlap status on every save, landing each as one commit on an
ordinary branch. A Git compatibility
layer can import history and export accepted work without defining the native
workflow. This direction is informed by
[Anthropic's Scion discussion](https://www.anthropic.com/engineering/redesigning-source-control);
Unbottle does not claim to implement Scion or provide its scale characteristics.

Every phase needs a complete human and agent workflow, permissions, failure
recovery, and migration tests. A thin adapter around a remote API is insufficient
if local work still depends on that API being available.

## Backups and migration

An external copy of selected PR records is useful, but GitHub does not contain
all Unbottle data. Walkthroughs, review organization, private drafts, media,
permissions, and synchronization state require Unbottle backups. Back up SQLite,
source history, lab source objects when enabled, and media together, retaining the secrets needed to decrypt
stored integration credentials through the existing secure operational process.
Consistent filesystem backups require stopped writers or a coordinated snapshot.
Encrypt exported backups, retain their integrity manifests, and restore to new
storage before validating it; a recovery tool must not overwrite a running
instance or silently discard existing volumes.

Audit retention is disabled by default. Removing old audit rows requires an
explicit operator action after a complete, verified archive; ordinary runtime
code retains append-only semantics. Tenant audit exports cannot include another
tenant's records, and archives must not include provider secrets or review text.

A restore must reconcile remote operations that succeeded after the restored
snapshot without duplicating them. A migration must preserve authorship,
discussion threads, review revisions, links, and pending work. Those obligations
apply whether the next backend is GitHub, another Git host, or a different
versioning system.
