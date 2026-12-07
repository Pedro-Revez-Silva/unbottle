-- Production query indexes for hot PR, media, walkthrough, auth, and sync tables.
CREATE INDEX IF NOT EXISTS idx_prs_repo_state ON prs(repo_id, state);
CREATE INDEX IF NOT EXISTS idx_media_pr ON media(pr_id);
CREATE INDEX IF NOT EXISTS idx_chapters_media_pos ON chapters(media_id, position);
CREATE INDEX IF NOT EXISTS idx_sections_pr_pos ON sections(pr_id, position);
CREATE INDEX IF NOT EXISTS idx_section_hunks_section ON section_hunks(section_id);
CREATE INDEX IF NOT EXISTS idx_api_tokens_user_tenant ON api_tokens(user_id, tenant_id);
CREATE INDEX IF NOT EXISTS idx_tenant_members_user ON tenant_members(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
CREATE INDEX IF NOT EXISTS idx_oauth_states_created ON oauth_states(created_at);
CREATE INDEX IF NOT EXISTS idx_inbound_tasks_due ON inbound_tasks(due_at);
