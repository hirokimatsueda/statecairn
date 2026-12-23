-- The schema of statecairn. Later changes are
-- added as further migrations.
--
-- The application connects as a member of the role statecairn_app, and
-- sync-tool-versions as a member of statecairn_toolsync. The operator
-- creates both roles (NOLOGIN) before the first migration; without them
-- this migration fails and nothing changes. Migrations run as a separate,
-- more privileged role.
--
-- Columns that were added after a table was first created come last in
-- it, in the order they were added.

-- Organizations, projects, workspaces and workspace tags.

CREATE TABLE organizations (
  id          text PRIMARY KEY,
  name        text NOT NULL UNIQUE
              CHECK (name ~ '^[A-Za-z0-9_-]{1,40}$'),
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE projects (
  id                  text PRIMARY KEY,
  organization_id     text NOT NULL REFERENCES organizations(id) ON DELETE RESTRICT,
  name                text NOT NULL
                      CHECK (name ~ '^[A-Za-z0-9_-][A-Za-z0-9 _-]{1,38}[A-Za-z0-9_-]$'),
  description         text NOT NULL DEFAULT '' CHECK (length(description) <= 256),
  is_default          boolean NOT NULL DEFAULT false,
  created_at          timestamptz NOT NULL DEFAULT now(),
  updated_at          timestamptz NOT NULL DEFAULT now(),
  -- How many phases of the project's runs may run at once: plans and
  -- applies in both of the queue's pools count.
  -- The owners change it with set-project-limits.
  max_concurrent_runs integer NOT NULL DEFAULT 3
                      CHECK (max_concurrent_runs BETWEEN 1 AND 100)
);
-- Project names are unique without regard to case, matching the
-- case-insensitive filter[names] lookup.
CREATE UNIQUE INDEX projects_name_ci ON projects (organization_id, lower(name));
CREATE UNIQUE INDEX projects_one_default ON projects (organization_id) WHERE is_default;

CREATE TABLE workspaces (
  id                       text PRIMARY KEY,
  organization_id          text NOT NULL REFERENCES organizations(id) ON DELETE RESTRICT,
  project_id               text NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  name                     text NOT NULL CHECK (name ~ '^[A-Za-z0-9_-]{1,90}$'),
  execution_mode           text NOT NULL DEFAULT 'remote'
                           CHECK (execution_mode IN ('remote', 'local')),
  terraform_version        text NOT NULL,
  auto_apply               boolean NOT NULL DEFAULT false,
  description              text NOT NULL DEFAULT '',
  locked_by_kind           text CHECK (locked_by_kind IN ('principal', 'run')),
  locked_by_id             text,
  locked_reason            text NOT NULL DEFAULT '',
  locked_at                timestamptz,
  -- Foreign keys to runs and state_versions are added with those tables.
  current_run_id           text,
  current_state_version_id text,
  created_at               timestamptz NOT NULL DEFAULT now(),
  updated_at               timestamptz NOT NULL DEFAULT now(),
  -- Which ServiceAccount the workspace's runner Jobs use: the project's
  -- (sc-p-…) or the workspace's own (sc-w-…). The names are derived from
  -- the IDs (kubernetes.md §3).
  runner_scope             text NOT NULL DEFAULT 'project'
                           CHECK (runner_scope IN ('project', 'workspace')),
  -- Whether the runner runs terraform init with -lockfile=readonly, so
  -- that a configuration whose dependency lock file is missing or
  -- incomplete fails instead of installing the newest providers its
  -- constraints allow. Only the
  -- administrative command set-provider-lock changes it.
  provider_lock_required   boolean NOT NULL DEFAULT true,
  UNIQUE (organization_id, name),
  CHECK ((locked_by_kind IS NULL) = (locked_by_id IS NULL)),
  -- The API checks the same limit first.
  CONSTRAINT workspaces_description_length CHECK (length(description) <= 256)
);
CREATE INDEX workspaces_project ON workspaces (project_id);

CREATE TABLE workspace_tags (
  workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  key          text NOT NULL CHECK (key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  value        text NOT NULL DEFAULT '' CHECK (length(value) <= 256),
  PRIMARY KEY (workspace_id, key)
);
CREATE INDEX workspace_tags_kv ON workspace_tags (key, value);

GRANT SELECT, INSERT, UPDATE, DELETE ON organizations, projects, workspaces, workspace_tags TO statecairn_app;

-- The audit log and its export to S3 with Object
-- Lock (T5).

CREATE TABLE audit_log (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  occurred_at     timestamptz NOT NULL DEFAULT now(),
  organization_id text,
  principal_id    text NOT NULL,
  action          text NOT NULL,
  target_type     text NOT NULL,
  target_id       text NOT NULL,
  outcome         text NOT NULL CHECK (outcome IN ('success', 'denied', 'error')),
  request_id      text,
  source_ip       inet,
  -- Only IDs, key names, attribute names and counts; never values,
  -- state contents or tokens.
  details         jsonb NOT NULL DEFAULT '{}',
  -- The ID of the transaction that wrote the row. An export takes the rows
  -- whose transaction ID lies between the previous export's bound and the
  -- current snapshot's xmin: every transaction below xmin has finished
  -- (PostgreSQL "Transaction ID and Snapshot Information Functions"), so a
  -- row committed late by a long transaction is never skipped, and no row
  -- is exported twice. xid8 does not wrap around.
  xact_id         xid8 NOT NULL DEFAULT pg_current_xact_id()
);
CREATE INDEX audit_log_target ON audit_log (target_type, target_id, occurred_at);
CREATE INDEX audit_log_org_time ON audit_log (organization_id, occurred_at);
CREATE INDEX audit_log_xact ON audit_log (xact_id);

-- One row: the transaction IDs below exported_below have been exported.
CREATE TABLE audit_export (
  singleton      boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  exported_below xid8 NOT NULL,
  exported_at    timestamptz
);
INSERT INTO audit_export (exported_below) VALUES ('0');

-- The audit log is append-only for the application.
GRANT SELECT, INSERT ON audit_log TO statecairn_app;
GRANT SELECT, UPDATE ON audit_export TO statecairn_app;

-- Users, teams, API tokens and role assignments.

CREATE TABLE users (
  id            text PRIMARY KEY,
  -- The numeric GitHub ID is the lookup key; logins can be renamed.
  github_id     bigint NOT NULL UNIQUE,
  github_login  text NOT NULL,
  is_disabled   boolean NOT NULL DEFAULT false,
  created_at    timestamptz NOT NULL DEFAULT now(),
  last_login_at timestamptz
);

CREATE TABLE teams (
  id               text PRIMARY KEY,
  organization_id  text NOT NULL REFERENCES organizations(id) ON DELETE RESTRICT,
  name             text NOT NULL CHECK (name ~ '^[A-Za-z0-9_-]{1,40}$'),
  github_org       text,
  github_team_slug text,
  -- Teams are linked to GitHub teams by numeric ID, not only by slug, so
  -- that a GitHub team deleted and recreated under the same slug does not
  -- inherit the link. Teams are
  -- linked with statecairn-api link-team, which looks the IDs up.
  github_org_id    bigint CHECK (github_org_id > 0),
  github_team_id   bigint CHECK (github_team_id > 0),
  UNIQUE (organization_id, name),
  -- A team with a GitHub team ID has the whole link.
  CONSTRAINT teams_github_link CHECK (
    github_team_id IS NULL
    OR (github_org IS NOT NULL AND github_team_slug IS NOT NULL AND github_org_id IS NOT NULL)
  )
);

CREATE TABLE team_members (
  team_id   text NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  user_id   text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  synced_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (team_id, user_id)
);
CREATE INDEX team_members_user ON team_members (user_id);

CREATE TABLE api_tokens (
  id           text PRIMARY KEY,
  -- Only the SHA-256 of the token is stored.
  token_sha256 bytea NOT NULL UNIQUE CHECK (length(token_sha256) = 32),
  owner_kind   text NOT NULL CHECK (owner_kind IN ('user', 'team')),
  owner_id     text NOT NULL,
  description  text NOT NULL DEFAULT '' CHECK (length(description) <= 256),
  created_by   text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  last_used_at timestamptz,
  revoked_at   timestamptz,
  CHECK (expires_at > created_at)
);

CREATE TABLE org_owners (
  organization_id text NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  team_id         text NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  PRIMARY KEY (organization_id, team_id)
);

CREATE TABLE project_team_roles (
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  team_id    text NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  role       text NOT NULL CHECK (role IN ('read', 'plan', 'write', 'maintain', 'admin')),
  PRIMARY KEY (project_id, team_id)
);
CREATE INDEX project_team_roles_team ON project_team_roles (team_id);

-- Overrides the project role of a team for one workspace, in either
-- direction; 'none' removes access.
CREATE TABLE workspace_team_roles (
  workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  team_id      text NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  role         text NOT NULL CHECK (role IN ('none', 'read', 'plan', 'write', 'maintain', 'admin')),
  PRIMARY KEY (workspace_id, team_id)
);
CREATE INDEX workspace_team_roles_team ON workspace_team_roles (team_id);

GRANT SELECT, INSERT, UPDATE, DELETE
  ON users, teams, team_members, org_owners, project_team_roles, workspace_team_roles
  TO statecairn_app;
-- Tokens are revoked rather than deleted, so that the audit log can refer
-- to them.
GRANT SELECT, INSERT, UPDATE ON api_tokens TO statecairn_app;

-- Browser sessions for the UI. Only the SHA-256 of
-- the session ID is stored.

CREATE TABLE sessions (
  id_sha256    bytea PRIMARY KEY CHECK (length(id_sha256) = 32),
  user_id      text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  -- Compared with the CSRF token of each form.
  csrf_secret  bytea NOT NULL CHECK (length(csrf_secret) = 32),
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_seen_at timestamptz NOT NULL DEFAULT now(),
  -- The absolute limit; the idle limit is checked against last_seen_at.
  expires_at   timestamptz NOT NULL,
  CHECK (expires_at > created_at)
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON sessions TO statecairn_app;

-- Tokens of capability URLs: the upload,
-- log-read and state-download URLs the CLI calls without a Bearer token
-- (or, for state downloads, with one as well). Only the SHA-256 of a
-- token is stored. target_id has no foreign key because the targets live
-- in several tables (cv-, sv-, plan-, apply-); a token only ever grants
-- access to the one target it was issued for.

CREATE TABLE capability_tokens (
  token_sha256 bytea PRIMARY KEY CHECK (length(token_sha256) = 32),
  kind         text NOT NULL CHECK (kind IN
               ('cv_upload', 'state_upload', 'json_state_upload', 'log_read', 'state_download')),
  target_id    text NOT NULL CHECK (target_id <> ''),
  single_use   boolean NOT NULL,
  expires_at   timestamptz NOT NULL,
  -- For a single-use token, when it was used; for others, the last use.
  used_at      timestamptz,
  -- The principal the token was issued for (audit).
  created_for  text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  CHECK (expires_at > created_at)
);
CREATE INDEX capability_tokens_expiry ON capability_tokens (expires_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON capability_tokens TO statecairn_app;

-- State versions and their outputs.
-- The State and JSON State bodies are kept encrypted
-- in S3 at keys made of the IDs (internal/statestore); only metadata is
-- here.

CREATE TABLE state_versions (
  id                 text PRIMARY KEY CHECK (id LIKE 'sv-%'),
  workspace_id       text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  serial             bigint NOT NULL CHECK (serial >= 0),
  lineage            text NOT NULL DEFAULT '' CHECK (length(lineage) <= 128),
  -- The MD5 of the State body the CLI declared on creation; the upload
  -- must match it.
  md5                bytea NOT NULL CHECK (length(md5) = 16),
  -- pending: created, State body not yet uploaded; finalized: uploaded;
  -- discarded: dropped by a force unlock while pending.
  status             text NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'finalized', 'discarded')),
  state_size         bigint CHECK (state_size >= 0),
  has_json_state     boolean NOT NULL DEFAULT false,
  created_by         text NOT NULL,
  created_at         timestamptz NOT NULL DEFAULT now(),
  finalized_at       timestamptz,
  -- The values of all the version's outputs, as a single envelope, so
  -- that writing a version takes one KMS data key for all its outputs.
  outputs_ciphertext bytea,
  -- The number of managed resources, counted from the JSON State when that
  -- is uploaded. NULL means it is not known: no JSON
  -- State, or one that could not be counted. Safe delete refuses a
  -- workspace unless its current version says 0.
  managed_resources  integer CHECK (managed_resources >= 0),
  -- The run that wrote the version; NULL for a
  -- version the CLI created (S-6). The foreign key is added with runs.
  run_id             text,
  -- For a rollback, the older version whose State it repeats with only the
  -- serial changed.
  rollback_of        text REFERENCES state_versions(id),
  CHECK ((status = 'finalized') = (finalized_at IS NOT NULL))
);
-- A discarded version does not keep its serial from being used again.
CREATE UNIQUE INDEX state_versions_serial ON state_versions (workspace_id, serial) WHERE status <> 'discarded';
-- At most one upload is pending per workspace.
CREATE UNIQUE INDEX state_versions_one_pending ON state_versions (workspace_id) WHERE status = 'pending';

ALTER TABLE workspaces ADD CONSTRAINT workspaces_current_state_version
  FOREIGN KEY (current_state_version_id) REFERENCES state_versions(id);

-- Names, sensitivity and types of outputs; the values are in
-- state_versions.outputs_ciphertext.
CREATE TABLE state_version_outputs (
  id               text PRIMARY KEY CHECK (id LIKE 'wsout-%'),
  state_version_id text NOT NULL REFERENCES state_versions(id) ON DELETE CASCADE,
  name             text NOT NULL CHECK (name ~ '^[A-Za-z_][A-Za-z0-9_-]{0,255}$'),
  sensitive        boolean NOT NULL,
  -- The type as the CLI describes it in json-state-outputs (a cty type in
  -- JSON), returned as detailed-type.
  detailed_type    jsonb NOT NULL,
  UNIQUE (state_version_id, name)
);

GRANT SELECT, INSERT, UPDATE ON state_versions TO statecairn_app;
GRANT SELECT, INSERT ON state_version_outputs TO statecairn_app;

-- Configuration versions. The
-- tar.gz is kept encrypted in S3 at a key made of the IDs
-- (internal/statestore); only metadata is here. auto-queue-runs is always
-- false.

CREATE TABLE configuration_versions (
  id                 text PRIMARY KEY CHECK (id LIKE 'cv-%'),
  workspace_id       text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  -- pending: created, archive not yet uploaded; fetching: being fetched
  -- from GitHub by the API; uploaded: checked and stored, usable by runs;
  -- errored: the upload was refused or failed; archived: the archive was
  -- deleted from S3, and the row is kept, with its size and SHA-256, for
  -- the runs that refer to it and for the audit trail.
  -- An archived version first keeps its object_key, until the object is
  -- deleted, so that a failed deletion is retried.
  status             text NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending', 'fetching', 'uploaded', 'errored', 'archived')),
  source             text NOT NULL DEFAULT 'cli' CHECK (source IN ('cli', 'github')),
  speculative        boolean NOT NULL DEFAULT false,
  provisional        boolean NOT NULL DEFAULT false,
  object_key         text,
  size_bytes         bigint CHECK (size_bytes >= 0),
  -- SHA-256 of the tar.gz as received, for the runner to check.
  sha256             bytea CHECK (length(sha256) = 32),
  error_message      text CHECK (length(error_message) <= 1024),
  created_by         text NOT NULL,
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now(),
  -- Where terraform runs, relative to the root.
  -- A version from GitHub holds the whole repository, so that
  -- modules outside the working directory can be referred to; the CLI's
  -- versions keep '' (the root). The runner checks the path again against
  -- the extracted files.
  working_directory  text NOT NULL DEFAULT ''
                     CHECK (length(working_directory) <= 1024 AND working_directory !~ '(^/|/$|\\|(^|/)\.\.?(/|$)|//)'),
  -- Where a version from GitHub came from.
  vcs_repo_id        bigint CHECK (vcs_repo_id > 0),
  vcs_repo_full_name text CHECK (length(vcs_repo_full_name) <= 255),
  vcs_branch         text CHECK (length(vcs_branch) <= 255),
  vcs_commit_sha     text CHECK (vcs_commit_sha ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'),
  vcs_pr_number      integer CHECK (vcs_pr_number > 0),
  -- A push's version is found again by the delivery that made it (an event
  -- tried again), not by its commit, so that a branch moved back to a
  -- commit applied before is planned again.
  vcs_delivery_id    text CHECK (vcs_delivery_id ~ '^[A-Za-z0-9-]{1,64}$'),
  CHECK (NOT (speculative AND provisional)),
  CONSTRAINT configuration_versions_check2 CHECK ((status = 'errored') = (error_message IS NOT NULL)),
  CONSTRAINT configuration_versions_stored_check CHECK (
    CASE status
      WHEN 'uploaded' THEN object_key IS NOT NULL AND size_bytes IS NOT NULL AND sha256 IS NOT NULL
      WHEN 'archived' THEN size_bytes IS NOT NULL AND sha256 IS NOT NULL
      ELSE object_key IS NULL AND size_bytes IS NULL AND sha256 IS NULL
    END),
  CONSTRAINT configuration_versions_vcs_check CHECK (
    (source = 'github') = (vcs_repo_id IS NOT NULL AND vcs_repo_full_name IS NOT NULL AND vcs_branch IS NOT NULL AND vcs_commit_sha IS NOT NULL))
);
CREATE INDEX configuration_versions_ws ON configuration_versions (workspace_id, created_at DESC);
-- Creation rate limits count each principal's versions of the last minute.
CREATE INDEX configuration_versions_created_by ON configuration_versions (created_by, created_at);
-- Candidates of the reconciler that archives old versions.
CREATE INDEX configuration_versions_uploaded ON configuration_versions (created_at) WHERE status = 'uploaded';
CREATE INDEX configuration_versions_unarchived ON configuration_versions (id) WHERE status = 'archived' AND object_key IS NOT NULL;
-- The per-repository creation limit
-- counts recent versions; an event's version is found again by workspace
-- and pull request, or by workspace and delivery.
CREATE INDEX configuration_versions_vcs_repo ON configuration_versions (vcs_repo_id, created_at) WHERE vcs_repo_id IS NOT NULL;
CREATE INDEX configuration_versions_vcs_pr ON configuration_versions (workspace_id, vcs_pr_number) WHERE vcs_pr_number IS NOT NULL;
CREATE INDEX configuration_versions_vcs_delivery ON configuration_versions (workspace_id, vcs_delivery_id) WHERE vcs_delivery_id IS NOT NULL;

GRANT SELECT, INSERT, UPDATE ON configuration_versions TO statecairn_app;

-- Runs, plans and applies.

CREATE TABLE runs (
  id                       text PRIMARY KEY CHECK (id LIKE 'run-%'),
  workspace_id             text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  configuration_version_id text NOT NULL REFERENCES configuration_versions(id),
  status                   text NOT NULL CHECK (status IN (
                             'pending', 'plan_queued', 'planning', 'planned', 'confirmed', 'apply_queued', 'applying',
                             'planned_and_finished', 'planned_and_saved', 'applied',
                             'discarded', 'errored', 'canceled', 'force_canceled')),
  -- cli: the CLI; github: a GitHub event; ui: started from the UI on the
  -- latest push to the tracked branch; drift: a drift
  -- check.
  source                   text NOT NULL DEFAULT 'cli' CHECK (source IN ('cli', 'github', 'ui', 'drift')),
  message                  text NOT NULL DEFAULT '' CHECK (length(message) <= 1024),
  plan_only                boolean NOT NULL DEFAULT false,
  save_plan                boolean NOT NULL DEFAULT false,
  is_destroy               boolean NOT NULL DEFAULT false,
  refresh                  boolean NOT NULL DEFAULT true,
  refresh_only             boolean NOT NULL DEFAULT false,
  -- -auto-approve as asked, and as allowed.
  auto_apply_requested     boolean NOT NULL DEFAULT false,
  auto_apply_effective     boolean NOT NULL DEFAULT false,
  target_addrs             text[] NOT NULL DEFAULT '{}',
  replace_addrs            text[] NOT NULL DEFAULT '{}',
  terraform_version        text NOT NULL,
  has_changes              boolean,
  -- True while the run holds its workspace (current_run_id and the run's
  -- lock); plan-only and save-plan runs do not hold it while planning.
  holds_workspace          boolean NOT NULL DEFAULT false,
  queued_at                timestamptz,
  job_name                 text,
  started_at               timestamptz,
  finished_at              timestamptz,
  created_by               text NOT NULL,
  created_at               timestamptz NOT NULL DEFAULT now(),
  updated_at               timestamptz NOT NULL DEFAULT now(),
  -- When a cancel of a run in a phase was asked; the run ends canceled
  -- when the phase reports, or force_canceled after the grace period.
  cancel_requested_at      timestamptz,
  -- The workspace's current State version when the plan started. An apply
  -- of a run whose workspace moved on since is refused (stale_state).
  input_state_version_id   text REFERENCES state_versions(id),
  confirmed_by             text,
  -- The -var values of the run, sealed as one envelope under the secrets
  -- key (sc-kind run-variables, bound to the run).
  -- NULL when the run has none. Never returned by the API.
  variables_ciphertext     bytea,
  -- When the runner last reported in.
  last_heartbeat_at        timestamptz,
  -- The approval policy as the run copied it when it was created, so that
  -- loosening a policy later does not let a waiting run skip its
  -- approvals. approvals_required is NULL for a run
  -- that needs no approval.
  approvals_required       integer CHECK (approvals_required BETWEEN 1 AND 5),
  approver_team_id         text,
  allow_self_approval      boolean,
  -- A run from GitHub is created by the system for the GitHub user who
  -- caused it (sender: the pull request's author or the pusher),
  -- and reports to a check run.
  -- check_run_state is the run status last reported to the check run, so
  -- that a change is reported once.
  vcs_installation_id      bigint CHECK (vcs_installation_id > 0),
  vcs_repo_id              bigint CHECK (vcs_repo_id > 0),
  vcs_pr_number            integer CHECK (vcs_pr_number > 0),
  vcs_commit_sha           text CHECK (vcs_commit_sha ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'),
  vcs_sender_id            bigint CHECK (vcs_sender_id > 0),
  vcs_sender_login         text CHECK (length(vcs_sender_login) <= 100),
  check_run_id             bigint CHECK (check_run_id > 0),
  check_run_state          text,
  -- The statecairn user the pusher (or, for a run from the UI, the
  -- commit's pusher) maps to, if any: the approval rules treat that user
  -- as the run's creator, so that under a policy without self-approval the
  -- pusher cannot approve their own change. vcs_forced records
  -- a forced push.
  vcs_sender_user_id       text,
  vcs_forced               boolean NOT NULL DEFAULT false,
  -- The environment variables the run planned with, kept for its apply:
  -- an apply runs with what was
  -- planned and approved, not with what the workspace holds when the
  -- apply starts. Sealed under the secrets key with sc-kind run-env.
  -- env_recorded is set when the plan recorded them; a NULL ciphertext
  -- then means none.
  env_ciphertext           bytea,
  env_recorded             boolean NOT NULL DEFAULT false,
  -- The status the run had when the notifications were last decided for
  -- it.
  notified_status          text,
  CHECK (NOT (is_destroy AND refresh_only)),
  CHECK (NOT (plan_only AND save_plan)),
  CHECK (NOT auto_apply_effective OR auto_apply_requested),
  CHECK (cardinality(target_addrs) <= 1000 AND cardinality(replace_addrs) <= 1000),
  CONSTRAINT runs_approval_copy CHECK (
    (approvals_required IS NULL) = (approver_team_id IS NULL) AND (approvals_required IS NULL) = (allow_self_approval IS NULL)),
  CONSTRAINT runs_vcs_check CHECK (
    (source = 'github') = (vcs_installation_id IS NOT NULL AND vcs_repo_id IS NOT NULL AND vcs_commit_sha IS NOT NULL AND vcs_sender_id IS NOT NULL)),
  CONSTRAINT runs_env_check CHECK (env_ciphertext IS NULL OR env_recorded)
);
CREATE INDEX runs_ws_created ON runs (workspace_id, created_at DESC, id DESC);
CREATE INDEX runs_queue ON runs (queued_at) WHERE status IN ('plan_queued', 'apply_queued');
CREATE INDEX runs_pending ON runs (workspace_id, created_at) WHERE status = 'pending';
-- One run holds a workspace at a time.
CREATE UNIQUE INDEX runs_one_active_per_ws ON runs (workspace_id) WHERE holds_workspace;
-- The dispatcher counts the runs in a phase on every pass, overall and per
-- project.
CREATE INDEX runs_in_phase ON runs (workspace_id) WHERE status IN ('planning', 'applying');
-- Creation rate limits count each principal's runs of the last minute.
CREATE INDEX runs_created_by ON runs (created_by, created_at);
-- The runs of a configuration version.
CREATE INDEX runs_configuration_version ON runs (configuration_version_id);
-- A pull request's older runs are found by workspace and number.
CREATE INDEX runs_vcs_ws_pr ON runs (workspace_id, vcs_pr_number) WHERE vcs_pr_number IS NOT NULL;
-- Runs whose check run is behind.
CREATE INDEX runs_check_run_behind ON runs (id) WHERE check_run_id IS NOT NULL AND check_run_state IS DISTINCT FROM status;
-- Runs whose notifications are not decided yet.
CREATE INDEX runs_notify_pending ON runs (updated_at, id) WHERE notified_status IS DISTINCT FROM status;

ALTER TABLE workspaces ADD CONSTRAINT workspaces_current_run
  FOREIGN KEY (current_run_id) REFERENCES runs(id);
ALTER TABLE state_versions ADD CONSTRAINT state_versions_run_id_fkey
  FOREIGN KEY (run_id) REFERENCES runs(id);

-- The plan and the apply of each run, created with it. The log columns
-- say how much of each log is stored, and the next chunk number expected.
CREATE TABLE plans (
  id                    text PRIMARY KEY CHECK (id LIKE 'plan-%'),
  run_id                text NOT NULL UNIQUE REFERENCES runs(id) ON DELETE CASCADE,
  status                text NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'queued', 'running', 'finished', 'errored', 'canceled', 'unreachable')),
  has_changes           boolean,
  resource_additions    integer CHECK (resource_additions >= 0),
  resource_changes      integer CHECK (resource_changes >= 0),
  resource_destructions integer CHECK (resource_destructions >= 0),
  resource_imports      integer CHECK (resource_imports >= 0),
  created_at            timestamptz NOT NULL DEFAULT now(),
  updated_at            timestamptz NOT NULL DEFAULT now(),
  log_bytes             bigint  NOT NULL DEFAULT 0 CHECK (log_bytes >= 0),
  log_next_seq          integer NOT NULL DEFAULT 0 CHECK (log_next_seq >= 0),
  log_truncated         boolean NOT NULL DEFAULT false,
  -- Which plan artifacts are stored. The objects are in S3
  -- under plan/, sealed with the State key.
  has_plan_file         boolean NOT NULL DEFAULT false,
  has_plan_json         boolean NOT NULL DEFAULT false,
  -- The plan's summary, without values: the runner counts the changes of `terraform show -json` into
  -- the resource_* columns and lists each changed resource's address and
  -- action, also for speculative plans, whose plan is not kept.
  resource_list         jsonb CHECK (jsonb_typeof(resource_list) = 'array'),
  resources_omitted     integer CHECK (resources_omitted >= 0)
);

CREATE TABLE applies (
  id            text PRIMARY KEY CHECK (id LIKE 'apply-%'),
  run_id        text NOT NULL UNIQUE REFERENCES runs(id) ON DELETE CASCADE,
  status        text NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'queued', 'running', 'finished', 'errored', 'canceled', 'unreachable')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  log_bytes     bigint  NOT NULL DEFAULT 0 CHECK (log_bytes >= 0),
  log_next_seq  integer NOT NULL DEFAULT 0 CHECK (log_next_seq >= 0),
  log_truncated boolean NOT NULL DEFAULT false
);

GRANT SELECT, INSERT, UPDATE ON runs, plans, applies TO statecairn_app;

-- Logs of plans and applies. Kept in the
-- database and deleted after the retention period. log_id is the
-- plan's or the apply's ID. seq is the sender's chunk number; byte_offset
-- is where the chunk starts in the log (STX and ETX, which the reader
-- adds, are not counted).

CREATE TABLE log_chunks (
  log_id      text    NOT NULL,
  seq         integer NOT NULL CHECK (seq >= 0),
  byte_offset bigint  NOT NULL CHECK (byte_offset >= 0),
  -- 64 KiB, plus the truncation notice on the chunk that crosses the limit.
  data        bytea   NOT NULL CHECK (length(data) BETWEEN 1 AND 65600),
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (log_id, seq)
);
CREATE INDEX log_chunks_offset ON log_chunks (log_id, byte_offset);

GRANT SELECT, INSERT, DELETE ON log_chunks TO statecairn_app;

-- The terraform releases runners may use, registered by sync-tool-versions
-- after it verifies the signature of their SHA256SUMS.
-- Rows are never deleted: a version dropped from the configured list
-- is disabled. Only sync-tool-versions registers versions; it connects as
-- a member of statecairn_toolsync. The application role only reads them,
-- so a compromised API server cannot point runners at another binary and
-- SHA-256 (threat model RR-3).

CREATE TABLE tool_versions (
  tool         text NOT NULL CHECK (tool IN ('terraform', 'tofu')),
  version      text NOT NULL CHECK (version ~ '^[0-9]+\.[0-9]+\.[0-9]+$'),
  os_arch      text NOT NULL CHECK (os_arch IN ('linux_amd64', 'linux_arm64')),
  download_url text NOT NULL CHECK (download_url LIKE 'https://%' AND length(download_url) <= 2048),
  sha256       bytea NOT NULL CHECK (length(sha256) = 32),
  enabled      boolean NOT NULL DEFAULT true,
  created_by   text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tool, version, os_arch)
);

-- The version a new workspace gets, per tool.
CREATE TABLE tool_default_versions (
  tool    text PRIMARY KEY CHECK (tool IN ('terraform', 'tofu')),
  version text NOT NULL CHECK (version ~ '^[0-9]+\.[0-9]+\.[0-9]+$')
);

GRANT SELECT ON tool_versions, tool_default_versions TO statecairn_app;
GRANT SELECT, INSERT, UPDATE ON tool_versions, tool_default_versions TO statecairn_toolsync;
GRANT INSERT ON audit_log TO statecairn_toolsync;

-- Workspace variables. Each value,
-- sensitive or not, is sealed on its own under the secrets key
-- (sc-kind=variable); the description is plain text, as in HCP.

CREATE TABLE variables (
  id               text PRIMARY KEY CHECK (id LIKE 'var-%'),
  workspace_id     text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  key              text NOT NULL CHECK (length(key) BETWEEN 1 AND 128),
  category         text NOT NULL CHECK (category IN ('terraform', 'env')),
  hcl              boolean NOT NULL DEFAULT false,
  sensitive        boolean NOT NULL DEFAULT false,
  description      text NOT NULL DEFAULT '' CHECK (char_length(description) <= 512),
  value_ciphertext bytea NOT NULL,
  -- Raised on every change; version-id is made from it.
  version          integer NOT NULL DEFAULT 1 CHECK (version >= 1),
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now(),
  -- The version of the value that the configuration file gave it.
  -- A sensitive value cannot be read back to be
  -- compared, so config-vars writes the value again when the file's
  -- version differs from this one. NULL when the value was set without a
  -- version; any change of the value without one clears it.
  value_version    integer CHECK (value_version >= 1),
  UNIQUE (workspace_id, category, key)
);
-- Environment variable names are unique without regard to case, so that
-- a second spelling cannot slip past the forbidden names.
CREATE UNIQUE INDEX variables_env_key_ci ON variables (workspace_id, lower(key)) WHERE category = 'env';

GRANT SELECT, INSERT, UPDATE, DELETE ON variables TO statecairn_app;

-- Approval policies. A policy belongs to a workspace
-- or a project; the workspace's wins. The owners set them with
-- administrative commands only. A run copies the policy that applies when
-- it is created (runs.approvals_required and the next two columns).

CREATE TABLE approval_policies (
  id                  text PRIMARY KEY CHECK (id LIKE 'ap-%'),
  organization_id     text NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  project_id          text REFERENCES projects(id) ON DELETE CASCADE,
  workspace_id        text REFERENCES workspaces(id) ON DELETE CASCADE,
  required_approvals  integer NOT NULL DEFAULT 1 CHECK (required_approvals BETWEEN 1 AND 5),
  -- Removing the approvers' team needs the policy removed first, so that
  -- no run waits for approvers who cannot exist.
  approver_team_id    text NOT NULL REFERENCES teams(id) ON DELETE RESTRICT,
  allow_self_approval boolean NOT NULL DEFAULT false,
  allow_auto_apply    boolean NOT NULL DEFAULT false,
  created_at          timestamptz NOT NULL DEFAULT now(),
  updated_at          timestamptz NOT NULL DEFAULT now(),
  CHECK ((project_id IS NULL) <> (workspace_id IS NULL))
);
CREATE UNIQUE INDEX approval_policies_project ON approval_policies (project_id) WHERE project_id IS NOT NULL;
CREATE UNIQUE INDEX approval_policies_workspace ON approval_policies (workspace_id) WHERE workspace_id IS NOT NULL;

CREATE TABLE run_approvals (
  run_id       text NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  principal_id text NOT NULL,
  decision     text NOT NULL CHECK (decision IN ('approve', 'reject')),
  comment      text NOT NULL DEFAULT '' CHECK (length(comment) <= 1024),
  decided_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (run_id, principal_id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON approval_policies TO statecairn_app;
GRANT SELECT, INSERT ON run_approvals TO statecairn_app;

-- GitHub webhooks. Installations and
-- the mapping of workspaces to repositories are written by the owners'
-- administrative commands; the receiver only reads them, to keep
-- events of repositories nobody mapped.

CREATE TABLE github_installations (
  installation_id bigint PRIMARY KEY CHECK (installation_id > 0),
  account_login   text NOT NULL,
  account_id      bigint NOT NULL CHECK (account_id > 0),
  created_at      timestamptz NOT NULL DEFAULT now(),
  -- The App the installation belongs to: NULL for the main App (the one of
  -- sign-in), or a project App's name. A delivery signed with one App's
  -- secret moves only the links made through that App's installations.
  app             text CHECK (app ~ '^[a-z0-9][a-z0-9-]{0,31}$')
);

CREATE TABLE workspace_vcs (
  workspace_id      text PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
  installation_id   bigint NOT NULL REFERENCES github_installations(installation_id),
  repo_id           bigint NOT NULL CHECK (repo_id > 0),  -- matched by number, never by name
  repo_full_name    text NOT NULL,                        -- for display
  branch            text NOT NULL CHECK (length(branch) BETWEEN 1 AND 255),
  working_directory text NOT NULL DEFAULT '' CHECK (working_directory !~ '(^/|\.\.)'),
  trigger_prefixes  text[] NOT NULL DEFAULT '{}',
  pr_plans_enabled  boolean NOT NULL DEFAULT true,
  apply_on_merge    boolean NOT NULL DEFAULT true,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX workspace_vcs_repo ON workspace_vcs (repo_id, branch);

-- Every verified delivery, once: a redelivery keeps its X-GitHub-Delivery. Kept for seven days.
CREATE TABLE github_deliveries (
  delivery_id text PRIMARY KEY CHECK (delivery_id ~ '^[A-Za-z0-9-]{1,64}$'),
  event       text NOT NULL CHECK (length(event) <= 64),
  outcome     text NOT NULL CHECK (outcome IN ('queued', 'ignored')),
  received_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX github_deliveries_received ON github_deliveries (received_at);

-- The events to process, with only the fields the processing needs.
-- Events held during maintenance mode may be
-- dropped when the mode is turned off: no
-- run is made from them. They stay, like done and failed events, until
-- their delivery is removed.
CREATE TABLE github_events (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  delivery_id     text NOT NULL UNIQUE REFERENCES github_deliveries(delivery_id) ON DELETE CASCADE,
  event           text NOT NULL CHECK (event IN ('pull_request', 'push')),
  payload         jsonb NOT NULL,
  status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'done', 'failed', 'dropped')),
  attempts        integer NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  -- A failed event is tried again after a growing wait, not at once, so
  -- that a short failure of GitHub does not leave a merge unapplied.
  next_attempt_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX github_events_pending ON github_events (next_attempt_at, id) WHERE status = 'pending';

GRANT SELECT, INSERT, UPDATE, DELETE ON github_installations, workspace_vcs, github_deliveries, github_events TO statecairn_app;

-- State rollbacks. A rollback makes a new state
-- version whose State is an older version's with only the serial changed.
-- The administrative command cannot decrypt the State, so it leaves a
-- request here and the API process carries it out.

CREATE TABLE state_rollback_requests (
  id                text PRIMARY KEY CHECK (id LIKE 'srr-%'),
  workspace_id      text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  target_version_id text NOT NULL REFERENCES state_versions(id) ON DELETE CASCADE,
  reason            text NOT NULL CHECK (length(reason) BETWEEN 1 AND 256),
  status            text NOT NULL DEFAULT 'requested'
                    CHECK (status IN ('requested', 'processing', 'succeeded', 'failed', 'expired')),
  -- Assigned when the API takes the request, so that the S3 keys of an
  -- interrupted rollback can be removed. No
  -- foreign key: the version row is written only when the rollback
  -- succeeds.
  new_version_id    text CHECK (new_version_id LIKE 'sv-%'),
  base_serial       bigint CHECK (base_serial >= -1),
  -- A short code only; never anything from the State.
  error             text CHECK (length(error) <= 64),
  requested_at      timestamptz NOT NULL DEFAULT now(),
  started_at        timestamptz,
  finished_at       timestamptz,
  CHECK ((status = 'requested') = (started_at IS NULL) OR status = 'expired'),
  CHECK ((status IN ('succeeded', 'failed', 'expired')) = (finished_at IS NOT NULL))
);
-- At most one open request per workspace.
CREATE UNIQUE INDEX state_rollback_requests_one_open ON state_rollback_requests (workspace_id)
  WHERE status IN ('requested', 'processing');

GRANT SELECT, INSERT, UPDATE ON state_rollback_requests TO statecairn_app;

-- GitHub repositories of an organization's Terraform modules.
-- A runner of the organization's runs gets a
-- token that may only read these repositories, so that git can clone
-- private modules. Repositories are kept by their numeric IDs, as for
-- linked workspaces; the full name is for display.

CREATE TABLE module_repositories (
  organization_id text NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  repo_id         bigint NOT NULL CHECK (repo_id > 0),
  installation_id bigint NOT NULL REFERENCES github_installations(installation_id),
  repo_full_name  text NOT NULL CHECK (length(repo_full_name) BETWEEN 3 AND 201),
  created_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (organization_id, repo_id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON module_repositories TO statecairn_app;

-- Google Cloud settings of a workspace or a project for workload identity
-- federation. A run of the workspace
-- gets a token signed by statecairn for the provider and impersonates the
-- phase's service account. The workspace's settings, if any, replace the
-- project's. The checks repeat internal/gcpcred.

CREATE TABLE gcp_credentials (
  organization_id         text NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  project_id              text REFERENCES projects(id) ON DELETE CASCADE,
  workspace_id            text REFERENCES workspaces(id) ON DELETE CASCADE,
  provider_name           text NOT NULL CHECK (provider_name ~ '^projects/[0-9]{1,20}/locations/global/workloadIdentityPools/[a-z0-9-]{1,63}/providers/[a-z0-9-]{1,63}$'),
  audience                text CHECK (audience ~ '^[!-~]+$' AND length(audience) <= 256),
  plan_service_account    text NOT NULL CHECK (plan_service_account ~ '^[a-z0-9-]{1,63}@[a-z0-9-]{1,63}\.iam\.gserviceaccount\.com$'),
  apply_service_account   text NOT NULL CHECK (apply_service_account ~ '^[a-z0-9-]{1,63}@[a-z0-9-]{1,63}\.iam\.gserviceaccount\.com$'),
  created_at              timestamptz NOT NULL DEFAULT now(),
  updated_at              timestamptz NOT NULL DEFAULT now(),
  CHECK ((project_id IS NULL) <> (workspace_id IS NULL))
);
CREATE UNIQUE INDEX gcp_credentials_project ON gcp_credentials (project_id) WHERE project_id IS NOT NULL;
CREATE UNIQUE INDEX gcp_credentials_workspace ON gcp_credentials (workspace_id) WHERE workspace_id IS NOT NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON gcp_credentials TO statecairn_app;

-- Maintenance mode: while it is on, the API
-- refuses requests that change infrastructure, State or settings, and the
-- queue starts no new phase. One row only. The administrative command
-- set-maintenance turns it on and off; it connects as the application
-- role, so the application may update the row. It is not a guard against
-- a compromised API server.

CREATE TABLE maintenance (
  id         boolean PRIMARY KEY DEFAULT true CHECK (id),
  enabled    boolean NOT NULL DEFAULT false,
  -- For the operator (show-maintenance) and the audit log; never shown to
  -- users.
  reason     text CHECK (length(reason) BETWEEN 1 AND 256),
  since      timestamptz,
  CHECK (enabled = (reason IS NOT NULL)),
  CHECK (enabled = (since IS NOT NULL))
);
INSERT INTO maintenance (id) VALUES (true);

GRANT SELECT, UPDATE ON maintenance TO statecairn_app;

-- Drift checks: plan-only runs that the system creates on
-- the latest push to a linked workspace's tracked branch, at an interval
-- an owner sets. The setting belongs to the link, so unlinking the
-- workspace removes it.

CREATE TABLE workspace_drift_checks (
  workspace_id     text PRIMARY KEY REFERENCES workspace_vcs(workspace_id) ON DELETE CASCADE,
  interval_seconds integer NOT NULL CHECK (interval_seconds BETWEEN 3600 AND 2592000),
  next_at          timestamptz NOT NULL,
  last_run_id      text REFERENCES runs(id) ON DELETE SET NULL,
  last_skip        text CHECK (length(last_skip) <= 1024),
  last_skip_at     timestamptz,
  CHECK ((last_skip IS NULL) = (last_skip_at IS NULL))
);
CREATE INDEX workspace_drift_checks_due ON workspace_drift_checks (next_at);

-- The administrative commands connect as the application role (as
-- deploy/k3s/admin.sh and docs/operations do), so set-drift-check inserts
-- and deletes through it.
GRANT SELECT, INSERT, UPDATE, DELETE ON workspace_drift_checks TO statecairn_app;

-- Notifications to Slack. The webhook URLs are
-- not here: they come from a file mounted from a Kubernetes Secret, and
-- the database knows a destination by its name only.

-- Which events of a project's or a workspace's runs go to which
-- destination. A workspace receives its own and its project's.
CREATE TABLE notification_subscriptions (
  id              text PRIMARY KEY CHECK (id LIKE 'nsub-%'),
  organization_id text NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  project_id      text REFERENCES projects(id) ON DELETE CASCADE,
  workspace_id    text REFERENCES workspaces(id) ON DELETE CASCADE,
  destination     text NOT NULL CHECK (destination ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
  events          text[] NOT NULL CHECK (
                    cardinality(events) BETWEEN 1 AND 9
                    AND events <@ ARRAY['needs_attention', 'errored', 'drifted', 'applied', 'created',
                                        'planning', 'applying', 'canceled', 'workspace_deleted']::text[]),
  created_by      text NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  CHECK ((project_id IS NULL) <> (workspace_id IS NULL)),
  -- workspace_deleted reaches a workspace's channel only through its
  -- project: the workspace's own subscriptions go with it.
  CHECK (workspace_id IS NULL OR NOT 'workspace_deleted' = ANY (events))
);
CREATE UNIQUE INDEX notification_subscriptions_project ON notification_subscriptions (project_id, destination) WHERE project_id IS NOT NULL;
CREATE UNIQUE INDEX notification_subscriptions_workspace ON notification_subscriptions (workspace_id, destination) WHERE workspace_id IS NOT NULL;
CREATE INDEX notification_subscriptions_org ON notification_subscriptions (organization_id);

-- One message to one destination. The message is built when the
-- row is added, so it can be sent after its run or workspace is gone.
CREATE TABLE notification_deliveries (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  destination text NOT NULL CHECK (destination ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
  run_id      text REFERENCES runs(id) ON DELETE SET NULL,
  event       text NOT NULL CHECK (event IN ('needs_attention', 'errored', 'drifted', 'applied', 'created',
                                               'planning', 'applying', 'canceled', 'workspace_deleted', 'test')),
  payload     jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 16384),
  status      text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
  attempts    integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_at     timestamptz NOT NULL DEFAULT now(),
  last_error  text CHECK (length(last_error) <= 256),
  created_at  timestamptz NOT NULL DEFAULT now(),
  sent_at     timestamptz,
  CHECK ((status = 'sent') = (sent_at IS NOT NULL))
);
CREATE INDEX notification_deliveries_pending ON notification_deliveries (next_at, id) WHERE status = 'pending';
CREATE INDEX notification_deliveries_created ON notification_deliveries (created_at);
CREATE INDEX notification_deliveries_destination ON notification_deliveries (destination, created_at DESC);

-- The API decides and sends; owners set subscriptions with administrative
-- commands, which connect as the application role.
GRANT SELECT, INSERT, UPDATE, DELETE ON notification_subscriptions, notification_deliveries TO statecairn_app;

-- GitHub Apps of projects. The Apps' secrets
-- are not here: they come from a file mounted from a Kubernetes Secret,
-- and the database knows a project App by its name only. Each
-- project links its workspaces with none or one App; one App may serve any
-- number of projects.

CREATE TABLE project_github_apps (
  project_id text PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  app        text NOT NULL CHECK (app ~ '^[a-z0-9][a-z0-9-]{0,31}$'),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX project_github_apps_app ON project_github_apps (app);

-- set-project-github-app writes through the application role.
GRANT SELECT, INSERT, UPDATE, DELETE ON project_github_apps TO statecairn_app;

-- Adopting state versions after a database restore.
-- Versions written after the backup are gone from the database but their
-- bodies remain in S3; the administrative command finds them in the
-- exported audit log and leaves one request per workspace here. The
-- API process, which alone may open the State, reads the bodies and
-- registers the versions.

CREATE TABLE state_adopt_requests (
  id                text PRIMARY KEY CHECK (id LIKE 'sar-%'),
  workspace_id      text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  -- The versions in serial order. No foreign key: the rows are written
  -- only when the request succeeds.
  version_ids       text[] NOT NULL CHECK (cardinality(version_ids) BETWEEN 1 AND 100),
  serials           bigint[] NOT NULL CHECK (cardinality(serials) = cardinality(version_ids)),
  reason            text NOT NULL CHECK (length(reason) BETWEEN 1 AND 256),
  status            text NOT NULL DEFAULT 'requested'
                    CHECK (status IN ('requested', 'processing', 'succeeded', 'failed', 'expired')),
  -- The serial of the workspace's newest version when the API took the
  -- request; nothing is registered if it changed meanwhile.
  base_serial       bigint CHECK (base_serial >= -1),
  -- The versions registered without outputs, on success.
  without_outputs   text[],
  -- A short code only, and the version it concerns; never anything from
  -- the State.
  error             text CHECK (length(error) <= 64),
  error_version_id  text CHECK (error_version_id LIKE 'sv-%'),
  requested_at      timestamptz NOT NULL DEFAULT now(),
  started_at        timestamptz,
  finished_at       timestamptz,
  CHECK ((status = 'requested') = (started_at IS NULL) OR status = 'expired'),
  CHECK ((status IN ('succeeded', 'failed', 'expired')) = (finished_at IS NOT NULL))
);
-- At most one open request per workspace.
CREATE UNIQUE INDEX state_adopt_requests_one_open ON state_adopt_requests (workspace_id)
  WHERE status IN ('requested', 'processing');

GRANT SELECT, INSERT, UPDATE ON state_adopt_requests TO statecairn_app;
