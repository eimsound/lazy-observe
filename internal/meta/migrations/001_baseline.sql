CREATE TABLE projects (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    slug TEXT NOT NULL UNIQUE,
    created_at TIMESTAMP NOT NULL
);

CREATE TABLE project_api_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL DEFAULT 'default',
    prefix TEXT NOT NULL,
    revoked BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMP NOT NULL,
    last_used_at TIMESTAMP NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT project_api_tokens_projects_api_tokens
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX project_api_tokens_project_id ON project_api_tokens (project_id);

CREATE TABLE source_map_upload_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    prefix TEXT NOT NULL,
    revoked BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMP NOT NULL,
    last_used_at TIMESTAMP NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT source_map_upload_tokens_projects_source_map_upload_tokens
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX source_map_upload_tokens_project_id ON source_map_upload_tokens (project_id);

CREATE TABLE users (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('admin', 'user')),
    display_name TEXT NULL,
    email TEXT NULL UNIQUE,
    created_at TIMESTAMP NOT NULL,
    last_login_at TIMESTAMP NULL,
    must_change_password BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE TABLE user_api_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    prefix TEXT NOT NULL,
    revoked BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMP NOT NULL,
    last_used_at TIMESTAMP NULL,
    project_scope TEXT NOT NULL DEFAULT 'all_accessible' CHECK (project_scope IN ('all_accessible', 'selected_projects')),
    user_id INTEGER NOT NULL,
    CONSTRAINT user_api_tokens_users_api_tokens
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE INDEX user_api_tokens_user_id ON user_api_tokens (user_id);

CREATE TABLE user_api_token_projects (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token_id INTEGER NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT user_api_token_projects_user_api_tokens_token_projects
        FOREIGN KEY (token_id) REFERENCES user_api_tokens (id) ON DELETE CASCADE,
    CONSTRAINT user_api_token_projects_projects_user_api_token_projects
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX user_api_token_projects_token_project
    ON user_api_token_projects (token_id, project_id);
CREATE INDEX user_api_token_projects_project_id
    ON user_api_token_projects (project_id);

CREATE TABLE project_members (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('member', 'viewer')),
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    CONSTRAINT project_members_projects_project_members
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE,
    CONSTRAINT project_members_users_project_members
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX project_members_project_user
    ON project_members (project_id, user_id);
CREATE INDEX project_members_project_id
    ON project_members (project_id);
CREATE INDEX project_members_user_id
    ON project_members (user_id);

CREATE TABLE sessions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token TEXT NOT NULL UNIQUE,
    user_id INTEGER NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    created_at TIMESTAMP NOT NULL,
    CONSTRAINT sessions_users_sessions
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);
CREATE INDEX sessions_user_id ON sessions (user_id);
CREATE INDEX sessions_expires_at ON sessions (expires_at);

CREATE TABLE notification_channels (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    type TEXT NOT NULL CHECK (type IN ('webhook', 'feishu', 'dingtalk', 'wecom', 'smtp', 'slack')),
    name TEXT NOT NULL,
    config JSON NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT notification_channels_projects_notification_channels
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX notification_channels_project_id ON notification_channels (project_id);
CREATE UNIQUE INDEX notification_channels_project_name ON notification_channels (project_id, name);

CREATE TABLE alert_rules (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    signal TEXT NOT NULL DEFAULT 'metrics' CHECK (signal IN ('metrics', 'logs')),
    evaluation_engine TEXT NOT NULL DEFAULT 'native' CHECK (evaluation_engine IN ('paused', 'native')),
    expr TEXT NOT NULL,
    "for" TEXT NOT NULL DEFAULT '0s',
    evaluation_interval TEXT NOT NULL DEFAULT '',
    repeat_interval TEXT NOT NULL DEFAULT '',
    severity TEXT NOT NULL DEFAULT 'warning',
    labels JSON NOT NULL,
    annotations JSON NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT alert_rules_projects_alert_rules
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX alert_rules_project_id ON alert_rules (project_id);
CREATE UNIQUE INDEX alert_rules_project_name ON alert_rules (project_id, name);

CREATE TABLE alert_rule_channels (
    alert_rule_id INTEGER NOT NULL,
    notification_channel_id INTEGER NOT NULL,
    PRIMARY KEY (alert_rule_id, notification_channel_id),
    CONSTRAINT alert_rule_channels_rule
        FOREIGN KEY (alert_rule_id) REFERENCES alert_rules (id) ON DELETE CASCADE,
    CONSTRAINT alert_rule_channels_channel
        FOREIGN KEY (notification_channel_id) REFERENCES notification_channels (id) ON DELETE CASCADE
);

CREATE TABLE silences (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    matchers JSON NOT NULL,
    starts_at TIMESTAMP NOT NULL,
    ends_at TIMESTAMP NOT NULL,
    comment TEXT NOT NULL DEFAULT '',
    creator TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT silences_projects_silences
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX silences_project_id ON silences (project_id);
CREATE INDEX silences_active_window ON silences (starts_at, ends_at);

CREATE TABLE alert_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    fingerprint TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('firing', 'resolved')),
    labels JSON NOT NULL,
    annotations JSON NOT NULL,
    starts_at TIMESTAMP NOT NULL,
    ends_at TIMESTAMP NULL,
    last_notified_at TIMESTAMP NULL,
    inhibited BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMP NOT NULL,
    rule_id INTEGER NOT NULL,
    CONSTRAINT alert_events_alert_rules_events
        FOREIGN KEY (rule_id) REFERENCES alert_rules (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX alert_events_fingerprint_rule ON alert_events (fingerprint, rule_id);
CREATE INDEX alert_events_status ON alert_events (status);
CREATE INDEX alert_events_inhibited ON alert_events (inhibited);
CREATE INDEX alert_events_rule_starts_at_id
    ON alert_events (rule_id, starts_at DESC, id DESC);
CREATE INDEX alert_events_rule_status_starts_at_id
    ON alert_events (rule_id, status, starts_at DESC, id DESC);
CREATE INDEX alert_events_updated_at ON alert_events (updated_at);

CREATE TABLE notification_deliveries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id INTEGER NOT NULL,
    rule_id INTEGER NULL,
    status TEXT NOT NULL,
    error TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL,
    created_at TIMESTAMP NOT NULL,
    CONSTRAINT notification_deliveries_channel
        FOREIGN KEY (channel_id) REFERENCES notification_channels (id) ON DELETE CASCADE,
    CONSTRAINT notification_deliveries_rule
        FOREIGN KEY (rule_id) REFERENCES alert_rules (id) ON DELETE SET NULL
);
CREATE INDEX notification_deliveries_created_at ON notification_deliveries (created_at);

CREATE TABLE issues (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    fingerprint TEXT NOT NULL,
    title TEXT NOT NULL,
    level TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved', 'ignored')),
    count INTEGER NOT NULL DEFAULT 0,
    user_count INTEGER NOT NULL DEFAULT 0,
    user_bitmap INTEGER NOT NULL DEFAULT 0,
    first_seen TIMESTAMP NOT NULL,
    last_seen TIMESTAMP NOT NULL,
    status_changed_at TIMESTAMP NOT NULL,
    regressed_at TIMESTAMP NULL,
    last_event_id TEXT NOT NULL,
    ai_analysis JSON NULL,
    ai_analysis_at TIMESTAMP NULL,
    ai_analysis_job_id INTEGER NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT issues_projects_issues
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION,
    CONSTRAINT issues_ai_analysis_job
        FOREIGN KEY (ai_analysis_job_id) REFERENCES issue_ai_jobs (id) ON DELETE SET NULL
);
CREATE UNIQUE INDEX issues_project_fingerprint ON issues (project_id, fingerprint);
CREATE INDEX issues_project_status_last_seen ON issues (project_id, status, last_seen);
CREATE INDEX issues_status_last_seen ON issues (status, last_seen);
CREATE INDEX issues_ai_analysis_job_id
    ON issues (ai_analysis_job_id) WHERE ai_analysis_job_id IS NOT NULL;

CREATE TABLE telemetry_inbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL,
    canonical_digest TEXT NOT NULL,
    payload BLOB NULL,
    payload_bytes INTEGER NOT NULL CHECK (payload_bytes >= 0),
    occurred_at TIMESTAMP NOT NULL,
    accepted_at TIMESTAMP NOT NULL,
    source_map_snapshot JSON NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'completed', 'terminal')),
    available_at TIMESTAMP NOT NULL,
    claim_owner TEXT NOT NULL DEFAULT '',
    claim_until TIMESTAMP NULL,
    claim_epoch INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT '',
    processed_at TIMESTAMP NULL,
    completed_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT telemetry_inbox_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX telemetry_inbox_project_event ON telemetry_inbox (project_id, event_id);
CREATE INDEX telemetry_inbox_project_status ON telemetry_inbox (project_id, status);
CREATE INDEX telemetry_inbox_due ON telemetry_inbox (status, available_at, id);
CREATE INDEX telemetry_inbox_status_accepted_at ON telemetry_inbox (status, accepted_at, id);
CREATE INDEX telemetry_inbox_claim_until ON telemetry_inbox (claim_until);
CREATE INDEX telemetry_inbox_completed_at ON telemetry_inbox (completed_at);

CREATE TABLE issue_lifecycle_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL,
    issue_id INTEGER NOT NULL,
    inbox_item_id INTEGER NOT NULL CHECK (inbox_item_id >= 0),
    kind TEXT NOT NULL CHECK (kind IN ('new_issue', 'regression')),
    title TEXT NOT NULL,
    level TEXT NOT NULL,
    seen_at TIMESTAMP NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'dispatched', 'failed')),
    available_at TIMESTAMP NOT NULL,
    claim_owner TEXT NOT NULL DEFAULT '',
    claim_until TIMESTAMP NULL,
    claim_epoch INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    dispatched_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    CONSTRAINT issue_lifecycle_events_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX issue_lifecycle_events_due ON issue_lifecycle_events (status, available_at, id);
CREATE INDEX issue_lifecycle_events_claim_until ON issue_lifecycle_events (claim_until);
CREATE INDEX issue_lifecycle_events_project_created ON issue_lifecycle_events (project_id, created_at);
CREATE INDEX issue_lifecycle_events_dispatched_at ON issue_lifecycle_events (dispatched_at);

CREATE TABLE telemetry_inbox_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    active_items INTEGER NOT NULL DEFAULT 0 CHECK (active_items >= 0),
    active_bytes INTEGER NOT NULL DEFAULT 0 CHECK (active_bytes >= 0),
    rejections_total INTEGER NOT NULL DEFAULT 0 CHECK (rejections_total >= 0),
    retries_total INTEGER NOT NULL DEFAULT 0 CHECK (retries_total >= 0),
    terminal_failures_total INTEGER NOT NULL DEFAULT 0 CHECK (terminal_failures_total >= 0),
    drops_total INTEGER NOT NULL DEFAULT 0 CHECK (drops_total >= 0),
    updated_at TIMESTAMP NOT NULL
);
INSERT INTO telemetry_inbox_state(id, updated_at) VALUES (1, CURRENT_TIMESTAMP);

CREATE TABLE replay_sessions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    started_at TIMESTAMP NOT NULL,
    last_seen_at TIMESTAMP NOT NULL,
    segment_count INTEGER NOT NULL DEFAULT 0 CHECK (segment_count >= 0),
    total_bytes INTEGER NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
    has_error BOOLEAN NOT NULL DEFAULT FALSE,
    release TEXT NULL,
    page_url TEXT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT replay_sessions_projects_replay_sessions
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX replay_sessions_project_session ON replay_sessions (project_id, session_id);
CREATE INDEX replay_sessions_project_last_seen ON replay_sessions (project_id, last_seen_at);
CREATE INDEX replay_sessions_last_seen_at ON replay_sessions (last_seen_at);

CREATE TABLE replay_segments (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    seq INTEGER NOT NULL CHECK (seq >= 0),
    started_at TIMESTAMP NOT NULL,
    last_seen_at TIMESTAMP NOT NULL,
    event_count INTEGER NOT NULL DEFAULT 0 CHECK (event_count >= 0),
    size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    payload_sha256 TEXT NOT NULL DEFAULT '',
    markers_json TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT replay_segments_projects_replay_segments
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX replay_segments_project_session_seq
    ON replay_segments (project_id, session_id, seq);

CREATE TABLE source_map_artifacts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    release TEXT NOT NULL,
    filename TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    sha256 TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT source_map_artifacts_projects_source_map_artifacts
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX source_map_artifacts_project_release_filename
    ON source_map_artifacts (project_id, release, filename);
CREATE INDEX source_map_artifacts_project_created_at
    ON source_map_artifacts (project_id, created_at);
CREATE INDEX source_map_artifacts_project_sha256
    ON source_map_artifacts (project_id, sha256);

CREATE TABLE project_alert_configs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    new_issue BOOLEAN NOT NULL DEFAULT TRUE,
    regression BOOLEAN NOT NULL DEFAULT TRUE,
    error_rate_threshold_per_min INTEGER NOT NULL DEFAULT 0 CHECK (error_rate_threshold_per_min >= 0),
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL UNIQUE,
    CONSTRAINT project_alert_configs_projects_alert_config
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);

CREATE TABLE project_alert_config_channels (
    project_alert_config_id INTEGER NOT NULL,
    notification_channel_id INTEGER NOT NULL,
    PRIMARY KEY (project_alert_config_id, notification_channel_id),
    CONSTRAINT project_alert_config_channels_config
        FOREIGN KEY (project_alert_config_id) REFERENCES project_alert_configs (id) ON DELETE CASCADE,
    CONSTRAINT project_alert_config_channels_channel
        FOREIGN KEY (notification_channel_id) REFERENCES notification_channels (id) ON DELETE CASCADE
);

CREATE TABLE scrape_targets (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    interval TEXT NOT NULL DEFAULT '30s',
    labels JSON NOT NULL DEFAULT '{}',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT scrape_targets_projects_scrape_targets
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX scrape_target_project_id_name ON scrape_targets (project_id, name);

CREATE TABLE inhibition_rules (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    source_matchers JSON NOT NULL,
    target_matchers JSON NOT NULL,
    equal_labels JSON NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    comment TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    project_id INTEGER NOT NULL,
    CONSTRAINT inhibition_rules_projects_inhibition_rules
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE INDEX inhibition_rules_project_enabled ON inhibition_rules (project_id, enabled);

CREATE TABLE profile_metas (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    upload_id TEXT NOT NULL,
    payload_sha256 TEXT NOT NULL,
    service TEXT NOT NULL,
    type TEXT NOT NULL CHECK (type IN ('cpu', 'heap', 'goroutine')),
    start TIMESTAMP NOT NULL,
    end TIMESTAMP NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    blob_key TEXT NOT NULL UNIQUE,
    labels JSON NOT NULL DEFAULT '{}',
    project_id INTEGER NOT NULL,
    CONSTRAINT profile_metas_projects_profile_metas
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE NO ACTION
);
CREATE UNIQUE INDEX profile_metas_project_upload_id
    ON profile_metas (project_id, upload_id);
CREATE INDEX profile_metas_project_service_type_start
    ON profile_metas (project_id, service, type, start);
CREATE INDEX profile_metas_project_end ON profile_metas (project_id, end);
CREATE INDEX profile_metas_end ON profile_metas (end);
CREATE INDEX profile_metas_project_blob_key ON profile_metas (project_id, blob_key);

CREATE TABLE alert_engine_members (
    member_id TEXT PRIMARY KEY,
    started_at TIMESTAMP NOT NULL,
    heartbeat_at TIMESTAMP NOT NULL,
    expires_at TIMESTAMP NOT NULL
);
CREATE INDEX alert_engine_members_expires_at ON alert_engine_members (expires_at);

CREATE TABLE alert_rule_leases (
    rule_id INTEGER PRIMARY KEY,
    owner_id TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    CONSTRAINT alert_rule_leases_rule
        FOREIGN KEY (rule_id) REFERENCES alert_rules (id) ON DELETE CASCADE
);
CREATE INDEX alert_rule_leases_expires_at ON alert_rule_leases (expires_at);

CREATE TABLE alert_rule_states (
    rule_id INTEGER NOT NULL,
    fingerprint TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'firing', 'recovered')),
    pending_since TIMESTAMP NULL,
    firing_since TIMESTAMP NULL,
    last_evaluated_at TIMESTAMP NOT NULL,
    labels JSON NOT NULL,
    annotations JSON NOT NULL,
    value REAL NULL,
    lease_epoch INTEGER NOT NULL,
    last_notified_at TIMESTAMP NULL,
    PRIMARY KEY (rule_id, fingerprint),
    CONSTRAINT alert_rule_states_rule
        FOREIGN KEY (rule_id) REFERENCES alert_rules (id) ON DELETE CASCADE
);
CREATE INDEX alert_rule_states_status ON alert_rule_states (status);

CREATE TABLE notification_outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    idempotency_key TEXT NOT NULL UNIQUE,
    project_id INTEGER NOT NULL,
    rule_id INTEGER NULL,
    channel_id INTEGER NOT NULL,
    payload JSON NOT NULL,
    priority INTEGER NOT NULL DEFAULT 0,
    ordering_key TEXT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processing', 'delivered', 'dead')),
    available_at TIMESTAMP NOT NULL,
    claim_owner TEXT NULL,
    claim_until TIMESTAMP NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    delivered_at TIMESTAMP NULL,
    CONSTRAINT notification_outbox_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE,
    CONSTRAINT notification_outbox_rule
        FOREIGN KEY (rule_id) REFERENCES alert_rules (id) ON DELETE SET NULL,
    CONSTRAINT notification_outbox_channel
        FOREIGN KEY (channel_id) REFERENCES notification_channels (id) ON DELETE CASCADE
);
CREATE INDEX notification_outbox_due
    ON notification_outbox (status, available_at, priority DESC, id);
CREATE INDEX notification_outbox_claim_until ON notification_outbox (claim_until);
CREATE INDEX notification_outbox_status_updated ON notification_outbox (status, updated_at);
CREATE INDEX notification_outbox_ordering
    ON notification_outbox (ordering_key, channel_id, status, id);
CREATE INDEX notification_outbox_project_id
    ON notification_outbox (project_id, id DESC);

CREATE TABLE audit_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL,
    actor_id INTEGER NULL,
    actor_username TEXT NOT NULL DEFAULT 'anonymous',
    actor_role TEXT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id INTEGER NULL,
    target_name TEXT NOT NULL DEFAULT '',
    target_role TEXT NOT NULL DEFAULT '',
    project_id INTEGER NULL,
    project_slug TEXT NOT NULL DEFAULT '',
    changed_fields TEXT NOT NULL DEFAULT '',
    success BOOLEAN NOT NULL DEFAULT TRUE,
    failure_reason TEXT NOT NULL DEFAULT '',
    http_method TEXT NOT NULL DEFAULT '',
    http_path TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL
);
CREATE INDEX audit_events_created_at ON audit_events (created_at);
CREATE INDEX audit_events_actor_created ON audit_events (actor_username, created_at);
CREATE INDEX audit_events_action_created ON audit_events (action, created_at);
CREATE INDEX audit_events_project_created ON audit_events (project_id, created_at);

CREATE TABLE ai_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    provider TEXT NOT NULL DEFAULT '',
    base_url TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    api_key_ciphertext TEXT NOT NULL DEFAULT '',
    max_tokens INTEGER NOT NULL DEFAULT 0,
    issue_analysis_retry_count INTEGER NOT NULL DEFAULT 1
        CHECK (issue_analysis_retry_count >= 0 AND issue_analysis_retry_count <= 5),
    issue_analysis_context_budget_bytes INTEGER NOT NULL DEFAULT 24576
        CHECK (issue_analysis_context_budget_bytes >= 4096 AND issue_analysis_context_budget_bytes <= 1048576),
    issue_analysis_history_retention_days INTEGER NULL
        CHECK (
            issue_analysis_history_retention_days IS NULL
            OR (issue_analysis_history_retention_days >= 1 AND issue_analysis_history_retention_days <= 365)
        ),
    issue_analysis_max_output_tokens INTEGER NULL
        CHECK (issue_analysis_max_output_tokens IS NULL OR issue_analysis_max_output_tokens >= 1024),
    issue_analysis_connect_timeout_seconds INTEGER NOT NULL DEFAULT 3
        CHECK (issue_analysis_connect_timeout_seconds >= 1 AND issue_analysis_connect_timeout_seconds <= 60),
    issue_analysis_total_timeout_seconds INTEGER NOT NULL DEFAULT 300
        CHECK (issue_analysis_total_timeout_seconds >= 30 AND issue_analysis_total_timeout_seconds <= 3600),
    provider_settings JSON NOT NULL DEFAULT '{}',
    updated_at TIMESTAMP NOT NULL,
    updated_by TEXT NOT NULL DEFAULT ''
);

CREATE TABLE platform_key_fingerprints (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    fingerprint TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL
);

CREATE TABLE platform_error_rate_buckets (
    project_id INTEGER NOT NULL,
    bucket_epoch INTEGER NOT NULL,
    count INTEGER NOT NULL DEFAULT 0 CHECK (count >= 0),
    PRIMARY KEY (project_id, bucket_epoch),
    CONSTRAINT platform_error_rate_buckets_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);

CREATE TABLE platform_alert_states (
    project_id INTEGER NOT NULL,
    kind TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('firing', 'resolved')),
    active_cycle INTEGER NOT NULL DEFAULT 0 CHECK (active_cycle >= 0),
    starts_at TIMESTAMP NULL,
    ends_at TIMESTAMP NULL,
    updated_at TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, kind),
    CONSTRAINT platform_alert_states_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE INDEX platform_alert_states_kind_status ON platform_alert_states (kind, status);

CREATE TABLE platform_alert_transitions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL,
    kind TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('firing', 'resolved')),
    cycle INTEGER NOT NULL CHECK (cycle > 0),
    starts_at TIMESTAMP NULL,
    ends_at TIMESTAMP NULL,
    window_count INTEGER NULL,
    threshold_per_min INTEGER NOT NULL DEFAULT 0,
    recorded_at TIMESTAMP NOT NULL,
    claim_token TEXT NULL,
    claim_until TIMESTAMP NULL,
    CONSTRAINT platform_alert_transitions_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE INDEX platform_alert_transitions_stream ON platform_alert_transitions (project_id, kind, id);

CREATE TABLE deleted_project_slugs (
    slug TEXT PRIMARY KEY,
    deleted_at TIMESTAMP NOT NULL,
    blobs_cleaned_at TIMESTAMP NULL
);
CREATE INDEX deleted_project_slugs_blobs_cleaned ON deleted_project_slugs (blobs_cleaned_at);

CREATE TABLE source_map_upload_pins (
    token TEXT NOT NULL,
    project_id INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    PRIMARY KEY (token, sha256),
    CONSTRAINT source_map_upload_pins_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE INDEX source_map_upload_pins_project_expires_at
    ON source_map_upload_pins (project_id, expires_at);
CREATE INDEX source_map_upload_pins_expires_at
    ON source_map_upload_pins (expires_at);

CREATE TABLE source_map_sweep_claims (
    token TEXT NOT NULL,
    project_id INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    expires_at TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, sha256),
    CONSTRAINT source_map_sweep_claims_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE INDEX source_map_sweep_claims_expires_at
    ON source_map_sweep_claims (expires_at);

CREATE TABLE project_ai_configs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL UNIQUE,
    automatic_issue_analysis_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    automatic_daily_limit INTEGER NOT NULL DEFAULT 20 CHECK (automatic_daily_limit >= 0),
    notify_on_automatic_analysis BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMP NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    CONSTRAINT project_ai_configs_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);

CREATE TABLE issue_ai_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL,
    issue_id INTEGER NOT NULL,
    trigger TEXT NOT NULL CHECK (trigger IN ('automatic', 'manual')),
    requested_by TEXT NULL CHECK (requested_by IS NULL OR requested_by <> ''),
    lifecycle_event_id INTEGER NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'running', 'succeeded', 'failed', 'cancelled')),
    terminal_reason TEXT NULL CHECK (terminal_reason IS NULL OR terminal_reason <> ''),
    context_cutoff_at TIMESTAMP NOT NULL,
    max_attempts INTEGER NOT NULL CHECK (max_attempts >= 1),
    context_budget_bytes INTEGER NOT NULL CHECK (context_budget_bytes > 0),
    attempts_used INTEGER NOT NULL DEFAULT 0 CHECK (attempts_used >= 0),
    prepare_failures INTEGER NOT NULL DEFAULT 0 CHECK (prepare_failures >= 0),
    eligible_at TIMESTAMP NOT NULL,
    claim_owner TEXT NULL CHECK (claim_owner IS NULL OR claim_owner <> ''),
    claim_epoch INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    lease_until TIMESTAMP NULL,
    completion_notice_state TEXT NULL CHECK (completion_notice_state IS NULL OR completion_notice_state IN ('pending', 'enqueued', 'skipped')),
    created_at TIMESTAMP NOT NULL,
    started_at TIMESTAMP NULL,
    finished_at TIMESTAMP NULL,
    updated_at TIMESTAMP NOT NULL,
    CHECK (
        (status = 'running' AND claim_owner IS NOT NULL AND lease_until IS NOT NULL AND claim_epoch > 0)
        OR (status <> 'running' AND claim_owner IS NULL AND lease_until IS NULL)
    ),
    CHECK (
        (status IN ('pending', 'running') AND finished_at IS NULL AND terminal_reason IS NULL)
        OR (status = 'succeeded' AND finished_at IS NOT NULL AND terminal_reason IS NULL)
        OR (status IN ('failed', 'cancelled') AND finished_at IS NOT NULL AND terminal_reason IS NOT NULL)
    ),
    CHECK (completion_notice_state IS NULL OR (status = 'succeeded' AND trigger = 'automatic')),
    CONSTRAINT issue_ai_jobs_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE,
    CONSTRAINT issue_ai_jobs_issue
        FOREIGN KEY (issue_id) REFERENCES issues (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX issue_ai_jobs_active_issue
    ON issue_ai_jobs (issue_id) WHERE status IN ('pending', 'running');
CREATE UNIQUE INDEX issue_ai_jobs_lifecycle_event_id
    ON issue_ai_jobs (lifecycle_event_id) WHERE lifecycle_event_id IS NOT NULL;
CREATE INDEX issue_ai_jobs_claim_due
    ON issue_ai_jobs (status, eligible_at, created_at, id);
CREATE INDEX issue_ai_jobs_status_lease_until
    ON issue_ai_jobs (status, lease_until);
CREATE INDEX issue_ai_jobs_project_trigger_created
    ON issue_ai_jobs (project_id, trigger, created_at);
CREATE INDEX issue_ai_jobs_issue_created
    ON issue_ai_jobs (issue_id, created_at DESC, id DESC);
CREATE INDEX issue_ai_jobs_status_finished
    ON issue_ai_jobs (status, finished_at, id);
CREATE INDEX issue_ai_jobs_completion_notice_pending
    ON issue_ai_jobs (completion_notice_state, finished_at, id) WHERE completion_notice_state = 'pending';

CREATE TABLE issue_ai_job_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL,
    actor TEXT NOT NULL CHECK (actor <> ''),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    issue_id INTEGER NOT NULL,
    job_id INTEGER NOT NULL,
    coalesced BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMP NOT NULL,
    CONSTRAINT issue_ai_job_requests_project
        FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE,
    CONSTRAINT issue_ai_job_requests_issue
        FOREIGN KEY (issue_id) REFERENCES issues (id) ON DELETE CASCADE,
    CONSTRAINT issue_ai_job_requests_job
        FOREIGN KEY (job_id) REFERENCES issue_ai_jobs (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX issue_ai_job_requests_project_actor_key
    ON issue_ai_job_requests (project_id, actor, idempotency_key);
CREATE INDEX issue_ai_job_requests_job_id
    ON issue_ai_job_requests (job_id);
CREATE INDEX issue_ai_job_requests_issue_id
    ON issue_ai_job_requests (issue_id);

CREATE TABLE issue_ai_context_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id INTEGER NOT NULL UNIQUE,
    context_text TEXT NOT NULL CHECK (context_text <> ''),
    digest TEXT NOT NULL CHECK (digest <> ''),
    omission_manifest JSON NOT NULL,
    context_bytes INTEGER NOT NULL CHECK (context_bytes > 0),
    created_at TIMESTAMP NOT NULL,
    CONSTRAINT issue_ai_context_snapshots_job
        FOREIGN KEY (job_id) REFERENCES issue_ai_jobs (id) ON DELETE CASCADE
);

CREATE TABLE issue_ai_attempts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id INTEGER NOT NULL,
    seq INTEGER NOT NULL CHECK (seq >= 1),
    claim_epoch INTEGER NOT NULL CHECK (claim_epoch > 0),
    status TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'succeeded', 'failed', 'lease_lost', 'cancelled')),
    error_class TEXT NULL CHECK (error_class IS NULL OR error_class <> ''),
    error_message TEXT NULL CHECK (error_message IS NULL OR (error_message <> '' AND length(error_message) <= 4096)),
    http_status INTEGER NULL CHECK (http_status IS NULL OR (http_status >= 100 AND http_status <= 999)),
    system_prompt TEXT NOT NULL,
    messages JSON NOT NULL,
    model_params JSON NOT NULL,
    provider TEXT NOT NULL CHECK (provider <> ''),
    model TEXT NOT NULL CHECK (model <> ''),
    thinking_config JSON NULL,
    base_url TEXT NOT NULL CHECK (base_url <> ''),
    protocol TEXT NOT NULL CHECK (protocol <> ''),
    connect_timeout_seconds INTEGER NOT NULL CHECK (connect_timeout_seconds > 0),
    total_timeout_seconds INTEGER NOT NULL CHECK (total_timeout_seconds > 0),
    max_response_bytes INTEGER NOT NULL CHECK (max_response_bytes > 0),
    response_content TEXT NULL,
    response_reasoning TEXT NULL,
    tool_calls JSON NULL,
    raw_usage TEXT NULL,
    input_tokens INTEGER NULL CHECK (input_tokens IS NULL OR input_tokens >= 0),
    output_tokens INTEGER NULL CHECK (output_tokens IS NULL OR output_tokens >= 0),
    total_tokens INTEGER NULL CHECK (total_tokens IS NULL OR total_tokens >= 0),
    reasoning_tokens INTEGER NULL CHECK (reasoning_tokens IS NULL OR reasoning_tokens >= 0),
    cache_read_tokens INTEGER NULL CHECK (cache_read_tokens IS NULL OR cache_read_tokens >= 0),
    cache_creation_tokens INTEGER NULL CHECK (cache_creation_tokens IS NULL OR cache_creation_tokens >= 0),
    provider_request_id TEXT NULL CHECK (provider_request_id IS NULL OR provider_request_id <> ''),
    finish_reason TEXT NULL CHECK (finish_reason IS NULL OR finish_reason <> ''),
    parse_error TEXT NULL CHECK (parse_error IS NULL OR parse_error <> ''),
    events_incomplete BOOLEAN NOT NULL DEFAULT FALSE,
    started_at TIMESTAMP NOT NULL,
    finished_at TIMESTAMP NULL,
    next_retry_at TIMESTAMP NULL,
    CHECK (
        (status = 'running' AND finished_at IS NULL AND error_class IS NULL)
        OR (status = 'succeeded' AND finished_at IS NOT NULL AND error_class IS NULL)
        OR (status = 'failed' AND finished_at IS NOT NULL AND error_class IS NOT NULL)
        OR (status IN ('lease_lost', 'cancelled') AND finished_at IS NOT NULL)
    ),
    CONSTRAINT issue_ai_attempts_job
        FOREIGN KEY (job_id) REFERENCES issue_ai_jobs (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX issue_ai_attempts_job_seq
    ON issue_ai_attempts (job_id, seq);
CREATE UNIQUE INDEX issue_ai_attempts_job_claim_epoch
    ON issue_ai_attempts (job_id, claim_epoch);

CREATE TABLE issue_ai_attempt_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    attempt_id INTEGER NOT NULL,
    seq INTEGER NOT NULL CHECK (seq >= 1),
    kind TEXT NOT NULL CHECK (kind IN ('reasoning', 'content')),
    data TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    CONSTRAINT issue_ai_attempt_events_attempt
        FOREIGN KEY (attempt_id) REFERENCES issue_ai_attempts (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX issue_ai_attempt_events_attempt_seq
    ON issue_ai_attempt_events (attempt_id, seq);

CREATE TABLE ai_agent_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL CHECK (name <> ''),
    token_hash TEXT NOT NULL UNIQUE CHECK (token_hash <> ''),
    prefix TEXT NOT NULL CHECK (prefix <> ''),
    created_by TEXT NOT NULL CHECK (created_by <> ''),
    created_at TIMESTAMP NOT NULL,
    revoked_at TIMESTAMP NULL,
    last_used_at TIMESTAMP NULL
);

CREATE TABLE ai_agents (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    instance_id TEXT NOT NULL UNIQUE CHECK (instance_id <> ''),
    token_id INTEGER NULL,
    name TEXT NOT NULL CHECK (name <> ''),
    mode TEXT NOT NULL CHECK (mode IN ('embedded', 'external')),
    version TEXT NOT NULL CHECK (version <> ''),
    protocol_version TEXT NOT NULL CHECK (protocol_version <> ''),
    concurrency INTEGER NOT NULL CHECK (concurrency >= 1),
    registered_at TIMESTAMP NOT NULL,
    last_heartbeat_at TIMESTAMP NOT NULL,
    CHECK (mode <> 'embedded' OR token_id IS NULL),
    CONSTRAINT ai_agents_token
        FOREIGN KEY (token_id) REFERENCES ai_agent_tokens (id) ON DELETE SET NULL
);
CREATE INDEX ai_agents_last_heartbeat_at
    ON ai_agents (last_heartbeat_at);
CREATE INDEX ai_agents_token_id
    ON ai_agents (token_id) WHERE token_id IS NOT NULL;

CREATE TABLE auth_cache_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0)
);
INSERT INTO auth_cache_state(id, revision) VALUES (1, 0);
