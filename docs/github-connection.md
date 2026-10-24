# Connecting GitHub

## Basic mode: each person's GitHub account

Register one **OAuth App** for the Unbottle deployment. A person signs in through
WorkOS, selects their workspace, and chooses **Connect GitHub**. They authorize
Unbottle once, then browse the repositories their account can access and connect
the ones they want to review. This needs no personal access token or GitHub App
installation. Basic mode acts through the user's existing GitHub permissions.

Connecting a repository starts importing open PRs. It does not change GitHub
permissions or give another workspace member access. Every reader independently
passes workspace membership and repository checks. Read-only GitHub users can
connect repositories they can read; write/admin operations retain their normal
requirements. Browsing alone never registers repositories or imports code.

OAuth credentials are encrypted using `UNBOTTLE_SECRET`, never returned to the
frontend or saved in a git remote/config. Fetches receive runtime-only credentials.
Outgoing review work is saved locally and copied as the original actor. Expiring
credentials refresh when the provider supplies a refresh token; revoked or expired
authorization requires reconnecting. This is not a promise of permanent access.

With no configured bot, background reads use exactly the account that connected
the repository (`repos.created_by`). Each read rechecks that account's workspace
membership and live GitHub permission. Unbottle never searches for another
member's token. A disconnected or revoked connector pauses background reads;
other permitted members can refresh manually through their own accounts. Old
repositories without a recorded connector need manual refresh or an explicit
connection reassignment; nobody is silently assigned to them. There is not yet
a UI for reassigning the connector, so use manual refresh until that is added.

## Register the OAuth App once per deployment

In GitHub **Settings → Developer settings → OAuth Apps → New OAuth App**, use:

| Field | Staging value |
|---|---|
| Application name | `Unbottle staging` |
| Homepage URL | `https://unbottle.example.com` |
| Authorization callback URL | `https://unbottle.example.com/auth/callback` |
| Device flow | Not required |

Use a separate registration for production. For another deployment, replace the
origin with its `UNBOTTLE_PUBLIC_URL`. Configure the server privately:

```dotenv
UNBOTTLE_GITHUB_CLIENT_ID=your_oauth_client_id
UNBOTTLE_GITHUB_CLIENT_SECRET_FILE=/run/secrets/unbottle/github-oauth-client-secret
```

Keep the actual secret in a private service-readable file outside the checkout;
see the Compose mounts/ownership in [self-hosting](self-hosting.md). The inline
`UNBOTTLE_GITHUB_CLIENT_SECRET` alternative still works; never configure both.
Leave GitHub App IDs, private keys, App slug and bot tokens unset in basic mode.
Keep WorkOS configured and restart after changing provider settings.

Unbottle requests `repo` and `read:org` for private code, PRs/reviews and
organization/team context. Scopes do not grant privileges the person lacks.
Organizations can require OAuth approval or an active SAML SSO session. Request
approval for Unbottle rather than disabling those policies. See
[OAuth scopes](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/scopes-for-oauth-apps)
and [organization approval](https://docs.github.com/en/organizations/managing-oauth-access-to-your-organizations-data/approving-oauth-apps-for-your-organization).

Incoming changes use periodic reconciliation (`UNBOTTLE_SYNC_PULL_INTERVAL`,
default `10m`) and manual refresh. The first import is scheduled on connection,
including when periodic polling is disabled.
No App webhook is needed to start. Saved outgoing work uses the normal sync queue.

## Optional GitHub App and bot mode

A GitHub App supplies installation credentials for background reads/webhooks and
can transport attributed review work when a repository administrator explicitly
enables bot transport. Follow the
[App configuration](self-hosting.md#optional-github-app).
`UNBOTTLE_GITHUB_APP_SLUG` supplies installation guidance in the UI. App user
tokens see the intersection of the person's access and approved installations.
A configured App/bot never falls back to a person's token when it fails. Bot
credentials never authorize a reader; outgoing user work never borrows the
repository connector's credentials.

## Live acceptance

With disposable data, verify connection once and reload without renewed GitHub
consent; private code/PR/comment import without a bot; initial and periodic reads;
outgoing copies as the acting user; a second member with less access; revocation
of GitHub authorization, repository access and WorkOS membership; outage warnings
and queued recovery without duplicates. Synthetic tests cover the implementation
but do not prove live OAuth/SSO approval or provider behavior.
