-- SmashMem Companion Schema (sm_*)
-- Coexists alongside SMASH/pgstore's 14 immutable pm_* tables with ZERO modifications to pm_*.

CREATE TABLE IF NOT EXISTS sm_threads (
    scope         TEXT NOT NULL,
    thread_id     TEXT NOT NULL,
    source_kind   TEXT NOT NULL, -- pi | codex | claude | agy | manual
    source_id     TEXT NOT NULL, -- links to pm_sources.source_id (M0)
    session_id    TEXT NOT NULL, -- links to pm_hg_artifacts.session_id (E)
    title         TEXT NOT NULL DEFAULT '',
    workspace     TEXT NOT NULL DEFAULT '',
    source_path   TEXT NOT NULL DEFAULT '',
    turn_count    INT NOT NULL DEFAULT 0,
    artifact_count INT NOT NULL DEFAULT 0,
    favorite      BOOLEAN NOT NULL DEFAULT FALSE,
    started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    imported_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    metadata      JSONB NOT NULL DEFAULT '{}'::jsonb,
    PRIMARY KEY (scope, thread_id)
);
CREATE INDEX IF NOT EXISTS sm_threads_source_kind_idx ON sm_threads (scope, source_kind, updated_at DESC);
CREATE INDEX IF NOT EXISTS sm_threads_workspace_idx ON sm_threads (scope, workspace);

CREATE TABLE IF NOT EXISTS sm_sync_cursors (
    scope        TEXT NOT NULL,
    source_kind  TEXT NOT NULL,
    source_key   TEXT NOT NULL,
    mtime_ns     BIGINT NOT NULL DEFAULT 0,
    byte_size    BIGINT NOT NULL DEFAULT 0,
    content_hash TEXT NOT NULL DEFAULT '',
    step_cursor  INT NOT NULL DEFAULT 0,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, source_kind, source_key)
);

CREATE TABLE IF NOT EXISTS sm_memory_meta (
    scope       TEXT NOT NULL,
    doc         TEXT NOT NULL,
    revision    INT NOT NULL,
    eid         TEXT NOT NULL,
    title       TEXT NOT NULL DEFAULT '',
    unit_type   TEXT NOT NULL DEFAULT 'fact', -- fact | decision | preference | procedure | insight | event | plan | context
    importance  DOUBLE PRECISION NOT NULL DEFAULT 0.6,
    labels      TEXT[] NOT NULL DEFAULT '{}',
    origin      TEXT NOT NULL DEFAULT 'manual', -- manual | mcp | cli | llm_distill
    favorite    BOOLEAN NOT NULL DEFAULT FALSE,
    thread_id   TEXT NOT NULL DEFAULT '',
    workspace   TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, doc, revision, eid)
);
ALTER TABLE sm_memory_meta ADD COLUMN IF NOT EXISTS workspace TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS sm_memory_meta_labels_idx ON sm_memory_meta USING GIN (labels);
CREATE INDEX IF NOT EXISTS sm_memory_meta_unit_type_idx ON sm_memory_meta (scope, unit_type, created_at DESC);
CREATE INDEX IF NOT EXISTS sm_memory_meta_workspace_idx ON sm_memory_meta (scope, workspace);

-- Extension Point 1: Custom Edge Vocabulary beyond SMASH's 5 core link kinds.
CREATE TABLE IF NOT EXISTS sm_ext_edge_types (
    scope              TEXT NOT NULL,
    name               TEXT NOT NULL,
    description        TEXT NOT NULL DEFAULT '',
    color              TEXT NOT NULL DEFAULT '#3e63dd',
    propagates_closure BOOLEAN NOT NULL DEFAULT FALSE,
    directed           BOOLEAN NOT NULL DEFAULT TRUE,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, name)
);

CREATE TABLE IF NOT EXISTS sm_ext_links (
    id          BIGSERIAL PRIMARY KEY,
    scope       TEXT NOT NULL,
    src_layer   TEXT NOT NULL, -- M0 | E | D | OVERLAY
    src_id      TEXT NOT NULL,
    dst_layer   TEXT NOT NULL, -- M0 | E | D | OVERLAY
    dst_id      TEXT NOT NULL,
    edge_type   TEXT NOT NULL,
    weight      DOUBLE PRECISION NOT NULL DEFAULT 1.0,
    metadata    JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sm_ext_links_src_idx ON sm_ext_links (scope, src_layer, src_id);
CREATE INDEX IF NOT EXISTS sm_ext_links_dst_idx ON sm_ext_links (scope, dst_layer, dst_id);

-- Extension Point 2: Pluggable Graph Overlays (entities, communities, labels, wiki, user overlays).
CREATE TABLE IF NOT EXISTS sm_overlays (
    scope       TEXT NOT NULL,
    overlay_id  TEXT NOT NULL,
    name        TEXT NOT NULL,
    kind        TEXT NOT NULL DEFAULT 'custom', -- entities | communities | labels | working_memory | custom
    description TEXT NOT NULL DEFAULT '',
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    color       TEXT NOT NULL DEFAULT '#0c6c86',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, overlay_id)
);

CREATE TABLE IF NOT EXISTS sm_overlay_nodes (
    scope       TEXT NOT NULL,
    overlay_id  TEXT NOT NULL,
    node_id     TEXT NOT NULL,
    label       TEXT NOT NULL,
    node_type   TEXT NOT NULL DEFAULT 'entity',
    anchor_layer TEXT NOT NULL DEFAULT 'D', -- D | E | M0
    anchor_id   TEXT NOT NULL DEFAULT '',
    properties  JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, overlay_id, node_id),
    FOREIGN KEY (scope, overlay_id) REFERENCES sm_overlays (scope, overlay_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS sm_overlay_edges (
    id          BIGSERIAL PRIMARY KEY,
    scope       TEXT NOT NULL,
    overlay_id  TEXT NOT NULL,
    src_node_id TEXT NOT NULL,
    dst_node_id TEXT NOT NULL,
    relation    TEXT NOT NULL DEFAULT 'relates_to',
    properties  JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (scope, overlay_id) REFERENCES sm_overlays (scope, overlay_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS sm_overlay_edges_idx ON sm_overlay_edges (scope, overlay_id);

-- Working Memory daily focus surface (Nowledge Mem parity).
CREATE TABLE IF NOT EXISTS sm_working_memory (
    scope      TEXT NOT NULL,
    day_key    TEXT NOT NULL,
    content    TEXT NOT NULL,
    source     TEXT NOT NULL DEFAULT 'manual', -- manual | llm_brief
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, day_key)
);

-- Background Jobs (session import + Hybrid LLM distillation/briefing/link suggestions).
CREATE TABLE IF NOT EXISTS sm_jobs (
    job_id     TEXT PRIMARY KEY,
    scope      TEXT NOT NULL,
    kind       TEXT NOT NULL, -- import | llm_distill | llm_brief | llm_links
    status     TEXT NOT NULL DEFAULT 'queued', -- queued | running | done | failed | skipped
    target     TEXT NOT NULL DEFAULT '',
    summary    TEXT NOT NULL DEFAULT '',
    error_text TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sm_jobs_scope_idx ON sm_jobs (scope, created_at DESC);
CREATE INDEX IF NOT EXISTS sm_jobs_scope_kind_target_idx ON sm_jobs (scope, kind, target, status, updated_at DESC);

-- LLM Proposals queue (suggested memories / links anchored to M0/E before admission into D).
CREATE TABLE IF NOT EXISTS sm_proposals (
    proposal_id   TEXT PRIMARY KEY,
    scope         TEXT NOT NULL,
    kind          TEXT NOT NULL, -- memory | link
    status        TEXT NOT NULL DEFAULT 'pending', -- pending | approved | rejected
    title         TEXT NOT NULL DEFAULT '',
    body          TEXT NOT NULL DEFAULT '',
    unit_type     TEXT NOT NULL DEFAULT 'insight',
    labels        TEXT[] NOT NULL DEFAULT '{}',
    projection_id TEXT NOT NULL DEFAULT '',
    manifest      TEXT[] NOT NULL DEFAULT '{}',
    thread_id     TEXT NOT NULL DEFAULT '',
    link_src      TEXT NOT NULL DEFAULT '',
    link_kind     TEXT NOT NULL DEFAULT '',
    link_dst      TEXT NOT NULL DEFAULT '',
    result_doc    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at   TIMESTAMPTZ
);
ALTER TABLE sm_proposals ADD COLUMN IF NOT EXISTS result_doc TEXT NOT NULL DEFAULT '';
ALTER TABLE sm_proposals ADD COLUMN IF NOT EXISTS manifest TEXT[] NOT NULL DEFAULT '{}';
CREATE INDEX IF NOT EXISTS sm_proposals_status_idx ON sm_proposals (scope, status, created_at DESC);

-- Step-0 inline recall FeedbackEvent ledger (core/knowledge.FeedbackEvent).
CREATE TABLE IF NOT EXISTS sm_feedback_events (
    scope          TEXT NOT NULL,
    event_id       TEXT NOT NULL,
    trace_id       TEXT NOT NULL,
    kind           TEXT NOT NULL,
    outcome        TEXT NOT NULL,
    occurred_at_ms BIGINT NOT NULL,
    payload        JSONB NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, event_id)
);
CREATE INDEX IF NOT EXISTS sm_feedback_events_scope_ts_idx ON sm_feedback_events (scope, occurred_at_ms DESC);

-- API & MCP Request Audit ring (for Desktop API Inspector).
CREATE TABLE IF NOT EXISTS sm_api_audit (
    id          BIGSERIAL PRIMARY KEY,
    scope       TEXT NOT NULL,
    transport   TEXT NOT NULL DEFAULT 'http', -- http | mcp
    method      TEXT NOT NULL,
    path        TEXT NOT NULL,
    status_code INT NOT NULL,
    duration_ms DOUBLE PRECISION NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sm_api_audit_idx ON sm_api_audit (created_at DESC);

-- Structured Agent Memory Hit Telemetry (for Magpie Dynamic Kanban & Desktop Live Trace Indicator).
CREATE TABLE IF NOT EXISTS sm_agent_hits (
    id            BIGSERIAL PRIMARY KEY,
    scope         TEXT NOT NULL,
    agent         TEXT NOT NULL DEFAULT 'mcp',
    transport     TEXT NOT NULL DEFAULT 'mcp',
    action        TEXT NOT NULL,
    lane          TEXT NOT NULL DEFAULT 'verified',
    outcome       TEXT NOT NULL DEFAULT 'hit',
    workspace     TEXT NOT NULL DEFAULT '',
    session_id    TEXT NOT NULL DEFAULT '',
    thread_id     TEXT NOT NULL DEFAULT '',
    query         TEXT NOT NULL DEFAULT '',
    matched_docs  TEXT[] NOT NULL DEFAULT '{}',
    withheld_docs TEXT[] NOT NULL DEFAULT '{}',
    payload_bytes INT NOT NULL DEFAULT 0,
    duration_ms   DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sm_agent_hits_scope_idx ON sm_agent_hits (scope, id DESC);
CREATE INDEX IF NOT EXISTS sm_agent_hits_thread_idx ON sm_agent_hits (scope, thread_id, id DESC);

-- Performance indexes for hot Library (M0), Artifacts (E), Memories (D), and Diary graph queries.
CREATE INDEX IF NOT EXISTS sm_threads_scope_source_idx ON sm_threads (scope, source_id);
CREATE INDEX IF NOT EXISTS sm_threads_scope_updated_idx ON sm_threads (scope, updated_at DESC, thread_id DESC);
CREATE INDEX IF NOT EXISTS sm_threads_scope_session_idx ON sm_threads (scope, session_id);
CREATE INDEX IF NOT EXISTS sm_memory_meta_scope_created_idx ON sm_memory_meta (scope, created_at DESC);
CREATE INDEX IF NOT EXISTS sm_proposals_link_approved_idx ON sm_proposals (scope, kind, status) WHERE kind = 'link' AND status = 'approved';
CREATE INDEX IF NOT EXISTS pm_hg_artifacts_scope_sess_step_idx ON pm_hg_artifacts (scope, session_id, step_idx DESC, artifact_id ASC);
CREATE INDEX IF NOT EXISTS pm_hg_artifacts_scope_idx ON pm_hg_artifacts (scope);
CREATE INDEX IF NOT EXISTS pm_hg_hyperedges_scope_idx ON pm_hg_hyperedges (scope);
CREATE INDEX IF NOT EXISTS pm_projections_scope_source_idx ON pm_projections (scope, source_id);
CREATE INDEX IF NOT EXISTS pm_projections_scope_active_idx ON pm_projections (scope, is_meta, branch_state);

-- Lightweight thread listing projection columns so summary list queries never read or detoast large metadata JSONB.
ALTER TABLE sm_threads ADD COLUMN IF NOT EXISTS list_summary TEXT;
ALTER TABLE sm_threads ADD COLUMN IF NOT EXISTS agent_name TEXT;

CREATE OR REPLACE FUNCTION sm_threads_sync_summary_cols() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.list_summary := left(COALESCE(NEW.metadata->>'summary', ''), 280);
    NEW.agent_name   := left(COALESCE(NEW.metadata->>'agent_name', ''), 120);
    RETURN NEW;
END $$;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
        WHERE tgname = 'sm_threads_sync_summary_cols_trg'
          AND tgrelid = 'sm_threads'::regclass
    ) THEN
        CREATE TRIGGER sm_threads_sync_summary_cols_trg
            BEFORE INSERT OR UPDATE OF metadata ON sm_threads
            FOR EACH ROW EXECUTE FUNCTION sm_threads_sync_summary_cols();
    END IF;
END $$;

UPDATE sm_threads
SET list_summary = left(COALESCE(metadata->>'summary', ''), 280),
    agent_name   = left(COALESCE(metadata->>'agent_name', ''), 120)
WHERE list_summary IS NULL OR agent_name IS NULL;

-- Tracks every M0 source_id contributing to a thread/session (including prefix sources reused across
-- incremental appends) together with the exact workspace of that session version so workspace-scoped
-- M0 search, memory workspace inference, graph enrichment, and withdrawal checks never bleed across
-- rewritten versions.
CREATE TABLE IF NOT EXISTS sm_thread_sources (
    scope      TEXT NOT NULL,
    thread_id  TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    source_id  TEXT NOT NULL,
    workspace  TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, thread_id, session_id, source_id)
);
ALTER TABLE sm_thread_sources ADD COLUMN IF NOT EXISTS workspace TEXT NOT NULL DEFAULT '';

DO $$
DECLARE
    pk_cols text;
BEGIN
    SELECT string_agg(a.attname, ',' ORDER BY k.ord) INTO pk_cols
    FROM pg_constraint c
    JOIN unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord) ON true
    JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
    WHERE c.conrelid = 'sm_thread_sources'::regclass AND c.contype = 'p';
    IF pk_cols = 'scope,thread_id,source_id' THEN
        ALTER TABLE sm_thread_sources DROP CONSTRAINT sm_thread_sources_pkey;
        ALTER TABLE sm_thread_sources ADD PRIMARY KEY (scope, thread_id, session_id, source_id);
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS sm_thread_sources_source_idx ON sm_thread_sources (scope, source_id);
CREATE INDEX IF NOT EXISTS sm_thread_sources_session_idx ON sm_thread_sources (scope, thread_id, session_id);

INSERT INTO sm_thread_sources (scope, thread_id, session_id, source_id, workspace, created_at)
SELECT scope, thread_id, session_id, source_id, workspace, COALESCE(updated_at, now())
FROM sm_threads
WHERE source_id <> ''
ON CONFLICT (scope, thread_id, session_id, source_id) DO NOTHING;

UPDATE sm_thread_sources ts
SET workspace = t.workspace
FROM sm_threads t
WHERE ts.scope = t.scope AND ts.thread_id = t.thread_id AND ts.session_id = t.session_id
  AND ts.workspace = '' AND t.workspace <> '';

-- Per-thread incremental ingest checkpoint storing exact prefix SHA-256 verification state and Layer-E tip.
CREATE TABLE IF NOT EXISTS sm_ingest_checkpoints (
    scope             TEXT NOT NULL,
    thread_id         TEXT NOT NULL,
    source_kind       TEXT NOT NULL,
    source_key        TEXT NOT NULL DEFAULT '',
    source_id         TEXT NOT NULL,
    session_id        TEXT NOT NULL,
    plan_suffix       TEXT NOT NULL,
    raw_bytes         BIGINT NOT NULL DEFAULT 0,
    raw_sha256        TEXT NOT NULL DEFAULT '',
    turn_count        INT NOT NULL DEFAULT 0,
    artifact_count    INT NOT NULL DEFAULT 0,
    last_step         INT NOT NULL DEFAULT 0,
    last_entry_id     TEXT NOT NULL DEFAULT '',
    last_emitted_edge TEXT NOT NULL DEFAULT '',
    last_batch_key    TEXT NOT NULL DEFAULT '',
    has_explicit_tree BOOLEAN NOT NULL DEFAULT FALSE,
    tip_meta_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, thread_id)
);
CREATE INDEX IF NOT EXISTS sm_ingest_checkpoints_key_idx ON sm_ingest_checkpoints (scope, source_kind, source_key);

-- Per-call Hybrid LLM usage and pre-flight guardrail ledger (distill, links, brief, ask).
CREATE TABLE IF NOT EXISTS sm_llm_usage (
    id                 BIGSERIAL PRIMARY KEY,
    scope              TEXT NOT NULL,
    task_kind          TEXT NOT NULL, -- distill | links | brief | ask
    provider           TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    requested_model    TEXT NOT NULL DEFAULT '',
    target_id          TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'ok', -- ok | error | budget_blocked
    http_status        INT NOT NULL DEFAULT 0,
    input_tokens       BIGINT NOT NULL DEFAULT 0,
    output_tokens      BIGINT NOT NULL DEFAULT 0,
    cache_read_tokens  BIGINT NOT NULL DEFAULT 0,
    cache_write_tokens BIGINT NOT NULL DEFAULT 0,
    reasoning_tokens   BIGINT NOT NULL DEFAULT 0,
    cost_usd           DOUBLE PRECISION NOT NULL DEFAULT 0,
    priced             BOOLEAN NOT NULL DEFAULT FALSE,
    duration_ms        DOUBLE PRECISION NOT NULL DEFAULT 0,
    error_code         TEXT NOT NULL DEFAULT '',
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE sm_llm_usage ADD COLUMN IF NOT EXISTS cache_write_tokens BIGINT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS sm_llm_usage_scope_ts_idx ON sm_llm_usage (scope, created_at DESC);
CREATE INDEX IF NOT EXISTS sm_llm_usage_scope_task_ts_idx ON sm_llm_usage (scope, task_kind, created_at DESC);
