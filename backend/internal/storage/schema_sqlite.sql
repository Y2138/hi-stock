-- Auto-generated SQLite WAL OLTP schema from active PostgreSQL tables (79 tables).
-- Large JSON payloads (>4KB) may store content-addressed Zstd references: "zstd:<sha256>".

CREATE TABLE IF NOT EXISTS "agent" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "name" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "is_main" INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_main_unique ON "agent" (is_main) WHERE is_main;
CREATE UNIQUE INDEX IF NOT EXISTS agent_name_key ON "agent" (lower(name));

CREATE TABLE IF NOT EXISTS "agent_memory_artifact" (
  "id" INTEGER,
  "title" TEXT,
  "category" TEXT,
  "summary" TEXT,
  "content" TEXT,
  "tags" TEXT,
  "scope" TEXT,
  "source_session_id" INTEGER,
  "source_run_type" TEXT,
  "source_run_id" INTEGER,
  "evidence" TEXT,
  "status" TEXT,
  "supersedes_id" INTEGER,
  "last_verified_at" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "review_ref" TEXT,
  "applies_to" TEXT,
  "memory_version" INTEGER,
  "refuted_by_ref" TEXT,
  "invalidation" TEXT,
  "refutation_conflict" TEXT,
  "refutation_pending_ref" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS agent_memory_query_idx ON "agent_memory_artifact" (status, category, last_verified_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS agent_memory_refutation_pending_idx ON "agent_memory_artifact" (refutation_pending_ref) WHERE (refutation_pending_ref IS NOT NULL);
CREATE INDEX IF NOT EXISTS agent_memory_refuted_idx ON "agent_memory_artifact" (refuted_by_ref) WHERE (refuted_by_ref IS NOT NULL);
CREATE INDEX IF NOT EXISTS agent_memory_review_ref_idx ON "agent_memory_artifact" (review_ref) WHERE (review_ref IS NOT NULL);

CREATE TABLE IF NOT EXISTS "agent_preset" (
  "preset_key" TEXT,
  "agent_id" INTEGER,
  "kind" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("preset_key")
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_preset_agent_id_key ON "agent_preset" (agent_id);

CREATE TABLE IF NOT EXISTS "agent_run_metric" (
  "id" INTEGER,
  "run_key" TEXT,
  "session_id" INTEGER,
  "model_id" INTEGER,
  "input_tokens" INTEGER,
  "output_tokens" INTEGER,
  "cache_read_tokens" INTEGER,
  "cache_write_tokens" INTEGER,
  "reasoning_tokens" INTEGER,
  "cost_amount" REAL,
  "estimated_system_tokens" INTEGER,
  "estimated_history_tokens" INTEGER,
  "estimated_tool_definition_tokens" INTEGER,
  "first_text_ms" INTEGER,
  "total_ms" INTEGER,
  "compaction_count" INTEGER,
  "status" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT,
  "fallback_from_model_key" TEXT,
  "fallback_target_model_key" TEXT,
  "fallback_reason" TEXT,
  "fallback_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS agent_run_metric_fallback_idx ON "agent_run_metric" (fallback_at) WHERE (fallback_at IS NOT NULL);
CREATE INDEX IF NOT EXISTS agent_run_metric_model_time ON "agent_run_metric" (model_id, started_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS agent_run_metric_run_key_key ON "agent_run_metric" (run_key);
CREATE INDEX IF NOT EXISTS agent_run_metric_session_time ON "agent_run_metric" (session_id, started_at DESC);

CREATE TABLE IF NOT EXISTS "agent_task_prompt" (
  "agent_id" INTEGER,
  "task_code" TEXT,
  "prompt_id" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("agent_id", "task_code")
);
CREATE INDEX IF NOT EXISTS agent_task_prompt_prompt_idx ON "agent_task_prompt" (prompt_id);

CREATE TABLE IF NOT EXISTS "agent_tool_audit" (
  "id" INTEGER,
  "session_id" INTEGER,
  "tool_name" TEXT,
  "args" TEXT,
  "result_sha256" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "agent_tool_evidence" (
  "id" INTEGER,
  "run_id" INTEGER,
  "branch_id" TEXT,
  "tool_name" TEXT,
  "tool_version" TEXT,
  "algo_version" TEXT,
  "request_hash" TEXT,
  "request_json" TEXT,
  "scope_key" TEXT,
  "as_of" TEXT,
  "available_at" TEXT,
  "data_kind" TEXT,
  "source" TEXT,
  "data_version" TEXT,
  "payload_json" TEXT,
  "gaps_json" TEXT,
  "attempt" INTEGER,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_tool_evidence_run_id_branch_id_tool_name_tool_version_key ON "agent_tool_evidence" (run_id, branch_id, tool_name, tool_version, algo_version, request_hash, scope_key);
CREATE INDEX IF NOT EXISTS idx_agent_tool_evidence_run ON "agent_tool_evidence" (run_id, branch_id, id);

CREATE TABLE IF NOT EXISTS "agent_tool_metric" (
  "id" INTEGER,
  "run_metric_id" INTEGER,
  "tool_call_id" TEXT,
  "tool_name" TEXT,
  "sequence_no" INTEGER,
  "duration_ms" INTEGER,
  "status" TEXT,
  "args_bytes" INTEGER,
  "result_bytes" INTEGER,
  "result_rows" INTEGER,
  "truncated" INTEGER,
  "started_at" TEXT,
  "finished_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_tool_metric_run_metric_id_tool_call_id_key ON "agent_tool_metric" (run_metric_id, tool_call_id);
CREATE INDEX IF NOT EXISTS agent_tool_metric_run_sequence ON "agent_tool_metric" (run_metric_id, sequence_no);

CREATE TABLE IF NOT EXISTS "agent_version" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "agent_id" INTEGER,
  "version_no" INTEGER,
  "prompt_revision_id" INTEGER,
  "model_id" INTEGER,
  "tools" TEXT,
  "change_summary" TEXT,
  "created_at" TEXT,
  "model_snapshot" TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS agent_version_agent_id_version_no_key ON "agent_version" (agent_id, version_no);
CREATE INDEX IF NOT EXISTS agent_version_agent_idx ON "agent_version" (agent_id, version_no DESC);

CREATE TABLE IF NOT EXISTS "analysis_action_intent" (
  "id" INTEGER,
  "run_id" INTEGER,
  "action_kind" TEXT,
  "dedup_key" TEXT,
  "payload_json" TEXT,
  "status" TEXT,
  "attempts" INTEGER,
  "last_error" TEXT,
  "claimed_at" TEXT,
  "delivered_at" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS analysis_action_intent_run_id_dedup_key_key ON "analysis_action_intent" (run_id, dedup_key);

CREATE TABLE IF NOT EXISTS "analysis_run" (
  "id" INTEGER,
  "analysis_type" TEXT,
  "request_json" TEXT,
  "input_summary" TEXT,
  "service_version" TEXT,
  "status" TEXT,
  "result_json" TEXT,
  "data_gaps" TEXT,
  "error_message" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS analysis_run_type_time ON "analysis_run" (analysis_type, created_at DESC);

CREATE TABLE IF NOT EXISTS "analysis_run_index" (
  "run_id" INTEGER,
  "domain" TEXT,
  "sub_kind" TEXT,
  "target_date" TEXT,
  "for_date" TEXT,
  "analysis_at" TEXT,
  "session_phase" TEXT,
  "trigger_kind" TEXT,
  "scope_key" TEXT,
  "scope_label" TEXT,
  "snapshot_id" INTEGER,
  "formal" INTEGER,
  "status" TEXT,
  "headline_json" TEXT,
  "published_at" TEXT,
  "data_mode" TEXT,
  PRIMARY KEY ("run_id")
);
CREATE INDEX IF NOT EXISTS idx_run_index_day_timeline ON "analysis_run_index" (domain, target_date, scope_key, analysis_at DESC, run_id DESC);
CREATE INDEX IF NOT EXISTS idx_run_index_formal ON "analysis_run_index" (domain, sub_kind, target_date DESC, published_at DESC) WHERE formal;
CREATE INDEX IF NOT EXISTS idx_run_index_home_latest ON "analysis_run_index" (target_date, domain, analysis_at DESC);

CREATE TABLE IF NOT EXISTS "analysis_snapshot" (
  "id" INTEGER,
  "run_id" INTEGER,
  "domain" TEXT,
  "trade_date" TEXT,
  "for_date" TEXT,
  "session_phase" TEXT,
  "as_of" TEXT,
  "captured_at" TEXT,
  "complete" INTEGER,
  "coverage_json" TEXT,
  "gaps_json" TEXT,
  "digest_sha256" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS analysis_snapshot_domain_day ON "analysis_snapshot" (domain, trade_date DESC, captured_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS analysis_snapshot_run_id_key ON "analysis_snapshot" (run_id);

CREATE TABLE IF NOT EXISTS "analysis_snapshot_part" (
  "id" INTEGER,
  "snapshot_id" INTEGER,
  "part_key" TEXT,
  "data_source" TEXT,
  "source_cache_id" INTEGER,
  "as_of" TEXT,
  "row_count" INTEGER,
  "payload_json" TEXT,
  "payload_sha256" TEXT,
  "algo_version" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS analysis_snapshot_part_snapshot_id_part_key_key ON "analysis_snapshot_part" (snapshot_id, part_key);

CREATE TABLE IF NOT EXISTS "auction_scope_assessment" (
  "id" INTEGER,
  "source_job_run_id" INTEGER,
  "assessment_output_id" INTEGER,
  "target_date" TEXT,
  "target_key" TEXT,
  "scope_kind" TEXT,
  "instrument_id" INTEGER,
  "attention_entry_id" INTEGER,
  "strategy_code" TEXT,
  "conclusion" TEXT,
  "metrics_summary" TEXT,
  "assessment_summary" TEXT,
  "data_status" TEXT,
  "data_time" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "account_id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  "source_output_ref" INTEGER,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS auction_scope_assessment_source_job_run_id_target_key_key ON "auction_scope_assessment" (source_job_run_id, target_key);

CREATE TABLE IF NOT EXISTS "candidate_selection_result" (
  "job_run_id" INTEGER,
  "target_date" TEXT,
  "source_context" TEXT,
  "result" TEXT,
  "status" TEXT,
  "updated_at" TEXT,
  "id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS candidate_selection_result_run_key ON "candidate_selection_result" (job_run_id);

CREATE TABLE IF NOT EXISTS "company_commodity_metric" (
  "id" INTEGER,
  "instrument_id" INTEGER,
  "commodity_code" TEXT,
  "report_period" TEXT,
  "published_at" TEXT,
  "revision_no" INTEGER,
  "metric_code" TEXT,
  "value" REAL,
  "unit" TEXT,
  "source_ref" TEXT,
  "raw_summary" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS company_commodity_metric_instrument_id_commodity_code_repor_key ON "company_commodity_metric" (instrument_id, commodity_code, report_period, published_at, revision_no, metric_code);
CREATE INDEX IF NOT EXISTS company_commodity_metric_point_in_time_idx ON "company_commodity_metric" (instrument_id, commodity_code, metric_code, published_at, report_period);

CREATE TABLE IF NOT EXISTS "company_commodity_profile" (
  "id" INTEGER,
  "instrument_id" INTEGER,
  "commodity_code" TEXT,
  "role" TEXT,
  "effective_from" TEXT,
  "effective_to" TEXT,
  "published_at" TEXT,
  "source_ref" TEXT,
  "raw_summary" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS company_commodity_profile_instrument_id_commodity_code_effe_key ON "company_commodity_profile" (instrument_id, commodity_code, effective_from, published_at);
CREATE INDEX IF NOT EXISTS company_commodity_profile_point_in_time_idx ON "company_commodity_profile" (instrument_id, commodity_code, published_at, effective_from);

CREATE TABLE IF NOT EXISTS "daily_plan_auction_assessment" (
  "id" INTEGER,
  "source_job_run_id" INTEGER,
  "assessment_output_id" INTEGER,
  "playbook_item_id" INTEGER,
  "code" TEXT,
  "conclusion" TEXT,
  "metrics_summary" TEXT,
  "assessment_summary" TEXT,
  "benchmark_tags" TEXT,
  "data_status" TEXT,
  "data_time" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "review_type" TEXT,
  "account_id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  "source_output_ref" INTEGER,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS daily_plan_auction_assessment_source_job_run_id_playbook_it_key ON "daily_plan_auction_assessment" (source_job_run_id, playbook_item_id);

CREATE TABLE IF NOT EXISTS "daily_plan_playbook" (
  "id" INTEGER,
  "source_job_run_id" INTEGER,
  "plan_output_id" INTEGER,
  "target_date" TEXT,
  "item_kind" TEXT,
  "instrument_id" INTEGER,
  "code" TEXT,
  "name" TEXT,
  "grade" TEXT,
  "priority" INTEGER,
  "action" TEXT,
  "trigger_kind" TEXT,
  "price_lower" REAL,
  "price_upper" REAL,
  "headline" TEXT,
  "auction_md" TEXT,
  "intraday_md" TEXT,
  "evidence_md" TEXT,
  "missing_md" TEXT,
  "invalidation_md" TEXT,
  "risk_md" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "strategy_code" TEXT,
  "strategy_runtime_version" INTEGER,
  "primary_evaluation_run_id" INTEGER,
  "fallback_evaluation_run_id" INTEGER,
  "primary_action" TEXT,
  "fallback_action" TEXT,
  "effective_action" TEXT,
  "evaluation_status" TEXT,
  "evaluation_data_date" TEXT,
  "evaluation_missing" TEXT,
  "key_levels" TEXT,
  "t_plan" TEXT,
  "account_id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  "source_output_ref" INTEGER,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS daily_plan_playbook_account_run_idx ON "daily_plan_playbook" (account_id, source_job_run_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS daily_plan_playbook_run_item_unique ON "daily_plan_playbook" (source_job_run_id, item_kind, code);

CREATE TABLE IF NOT EXISTS "data_readiness" (
  "target_date" TEXT,
  "scope" TEXT,
  "ready" INTEGER,
  "ready_count" INTEGER,
  "missing" TEXT,
  "gaps" TEXT,
  "source_run_id" INTEGER,
  "published_by" TEXT,
  "version" INTEGER,
  "checked_at" TEXT,
  "published_at" TEXT,
  PRIMARY KEY ("target_date", "scope")
);
CREATE INDEX IF NOT EXISTS data_readiness_published ON "data_readiness" (target_date, published_at DESC);

CREATE TABLE IF NOT EXISTS "email_delivery" (
  "id" INTEGER,
  "output_id" INTEGER,
  "kind" TEXT,
  "subject" TEXT,
  "content" TEXT,
  "status" TEXT,
  "attempts" INTEGER,
  "next_attempt_at" TEXT,
  "lease_until" TEXT,
  "error" TEXT,
  "channel_revision" INTEGER,
  "created_at" TEXT,
  "sent_at" TEXT,
  "event_key" TEXT,
  "task_code" TEXT,
  "target_date" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS email_delivery_created ON "email_delivery" (created_at DESC, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS email_delivery_event_key ON "email_delivery" (event_key) WHERE (event_key IS NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS email_delivery_output_id_key ON "email_delivery" (output_id);

CREATE TABLE IF NOT EXISTS "email_notification_setting" (
  "singleton" INTEGER,
  "enabled" INTEGER,
  "smtp_host" TEXT,
  "smtp_port" INTEGER,
  "smtp_secure" INTEGER,
  "smtp_user" TEXT,
  "smtp_password" TEXT,
  "from_address" TEXT,
  "recipients" TEXT,
  "job_codes" TEXT,
  "revision" INTEGER,
  "updated_at" TEXT,
  "alert_codes" TEXT,
  PRIMARY KEY ("singleton")
);

-- 经验提案队列：经验提炼 Agent（distill）与盘后复盘（recap）产出的候选经验，
-- 人工审核后写入 agent_memory_artifact。口径见 specs/经验管理与Agent进化闭环/评审说明.md §2。
CREATE TABLE IF NOT EXISTS "experience_proposal" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "run_id" INTEGER,
  "source_type" TEXT NOT NULL DEFAULT 'distill',
  "source_label" TEXT NOT NULL DEFAULT '',
  "target_date" TEXT NOT NULL DEFAULT '',
  "action" TEXT NOT NULL,
  "target_memory_id" INTEGER,
  "domain" TEXT NOT NULL DEFAULT 'market',
  "title" TEXT NOT NULL DEFAULT '',
  "summary" TEXT NOT NULL DEFAULT '',
  "content" TEXT NOT NULL DEFAULT '',
  "invalidation" TEXT NOT NULL DEFAULT '',
  "tags_json" TEXT NOT NULL DEFAULT '[]',
  "rationale" TEXT NOT NULL DEFAULT '',
  "evidence_json" TEXT NOT NULL DEFAULT '[]',
  "verdict" TEXT NOT NULL DEFAULT '',
  "status" TEXT NOT NULL DEFAULT 'pending',
  "decision_note" TEXT NOT NULL DEFAULT '',
  "applied_memory_id" INTEGER,
  "created_at" TEXT NOT NULL,
  "decided_at" TEXT
);
CREATE INDEX IF NOT EXISTS experience_proposal_status_idx ON "experience_proposal" (status, id DESC);

CREATE TABLE IF NOT EXISTS "futures_receipt_observation" (
  "product_code" TEXT,
  "report_date" TEXT,
  "external_code" TEXT,
  "amount" REAL,
  "amount_change" REAL,
  "equivalent_lots" REAL,
  "source" TEXT,
  "unit" TEXT,
  "published_at" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("product_code", "report_date", "external_code", "source")
);

CREATE TABLE IF NOT EXISTS "futures_sync_coverage" (
  "product_code" TEXT,
  "target_date" TEXT,
  "dataset" TEXT,
  "status" TEXT,
  "expected_count" INTEGER,
  "written_count" INTEGER,
  "latest_date" TEXT,
  "source" TEXT,
  "gaps" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("product_code", "target_date", "dataset")
);

CREATE TABLE IF NOT EXISTS "hithink_dataset_snapshot" (
  "id" INTEGER,
  "capability" TEXT,
  "request_key" TEXT,
  "request_params" TEXT,
  "as_of_date" TEXT,
  "source_timestamp_ms" INTEGER,
  "data_status" TEXT,
  "row_count" INTEGER,
  "payload" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS hithink_dataset_snapshot_capability_request_key_key ON "hithink_dataset_snapshot" (capability, request_key);
CREATE INDEX IF NOT EXISTS hithink_dataset_snapshot_lookup ON "hithink_dataset_snapshot" (capability, as_of_date DESC, fetched_at DESC);

CREATE TABLE IF NOT EXISTS "intraday_fetch_cache" (
  "id" INTEGER,
  "trade_date" TEXT,
  "dataset_key" TEXT,
  "scope_hash" TEXT,
  "as_of" TEXT,
  "fetched_at" TEXT,
  "expires_at" TEXT,
  "source_channel" TEXT,
  "row_count" INTEGER,
  "coverage_json" TEXT,
  "payload_json" TEXT,
  "payload_sha256" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS intraday_fetch_cache_lookup ON "intraday_fetch_cache" (trade_date, dataset_key, scope_hash, fetched_at DESC);

CREATE TABLE IF NOT EXISTS "intraday_position_risk" (
  "id" INTEGER,
  "trade_date" TEXT,
  "code" TEXT,
  "name" TEXT,
  "risk" TEXT,
  "key_level" TEXT,
  "reason" TEXT,
  "sample_at" TEXT,
  "data_time" TEXT,
  "model_key" TEXT,
  "input_sha256" TEXT,
  "updated_at" TEXT,
  "account_id" INTEGER,
  "action" TEXT,
  "add_plan" TEXT,
  "reduce_plan" TEXT,
  "emotion" TEXT,
  "last_alert_signal" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS intraday_position_risk_account_unique ON "intraday_position_risk" (account_id, trade_date, code);
CREATE INDEX IF NOT EXISTS intraday_position_risk_date_updated ON "intraday_position_risk" (trade_date, updated_at DESC);

CREATE TABLE IF NOT EXISTS "job_definition" (
  "id" INTEGER,
  "code" TEXT,
  "name" TEXT,
  "cron" TEXT,
  "job_type" TEXT,
  "config" TEXT,
  "enabled" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  "prompt_id" INTEGER,
  "model_id" INTEGER,
  "purpose" TEXT,
  "phase" TEXT,
  "priority" INTEGER,
  "strategy_code" TEXT,
  "agent_role" TEXT,
  "trading_day_only" INTEGER,
  "execution_scope" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS job_definition_code_key ON "job_definition" (code);
CREATE UNIQUE INDEX IF NOT EXISTS job_definition_enabled_strategy_role_unique ON "job_definition" (strategy_code, agent_role) WHERE (enabled AND (strategy_code IS NOT NULL) AND (agent_role IS NOT NULL));

CREATE TABLE IF NOT EXISTS "job_prompt" (
  "id" INTEGER,
  "code" TEXT,
  "name" TEXT,
  "status" TEXT,
  "legacy_path" TEXT,
  "current_revision_id" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS job_prompt_code_key ON "job_prompt" (code);
CREATE UNIQUE INDEX IF NOT EXISTS job_prompt_legacy_path_key ON "job_prompt" (legacy_path);

CREATE TABLE IF NOT EXISTS "job_prompt_revision" (
  "id" INTEGER,
  "prompt_id" INTEGER,
  "revision_no" INTEGER,
  "content" TEXT,
  "sha256" TEXT,
  "source" TEXT,
  "base_revision_id" INTEGER,
  "change_summary" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS job_prompt_revision_id_prompt_id_key ON "job_prompt_revision" (id, prompt_id);
CREATE UNIQUE INDEX IF NOT EXISTS job_prompt_revision_prompt_id_revision_no_key ON "job_prompt_revision" (prompt_id, revision_no);
CREATE INDEX IF NOT EXISTS job_prompt_revision_prompt_time ON "job_prompt_revision" (prompt_id, revision_no DESC);

CREATE TABLE IF NOT EXISTS "job_run" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "job_id" INTEGER,
  "target_date" TEXT,
  "trigger_kind" TEXT,
  "scheduled_for" TEXT,
  "status" TEXT,
  "attempt_count" INTEGER,
  "next_retry_at" TEXT,
  "log" TEXT,
  "artifacts" TEXT,
  "data_gaps" TEXT,
  "result_md" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT,
  "prompt_revision_id" INTEGER,
  "session_id" INTEGER,
  "strategy_change_seq" INTEGER,
  "strategy_snapshot_hash" TEXT,
  "account_id" INTEGER,
  "run_snapshot" TEXT,
  "dispatch_scope" TEXT,
  "dispatch_no" INTEGER,
  "analysis_at" TEXT,
  "session_phase" TEXT,
  "scope_key" TEXT,
  "snapshot_id" INTEGER,
  "side_effect_policy" TEXT,
  "pipeline_protocol" TEXT,
  "force_refresh" INTEGER,
  "formal" INTEGER,
  "supersedes_run_id" INTEGER,
  "pipeline_resume_stage" TEXT,
  "retry_requested_attempt" INTEGER,
  "evidence_scope_key" TEXT,
  "evidence_anchor_at" TEXT,
  "evidence_cutoff_at" TEXT,
  "evidence_source" TEXT,
  "evidence_data_version" TEXT,
  "evidence_attempt" INTEGER,
  "evidence_replay_only" INTEGER
);
CREATE INDEX IF NOT EXISTS idx_job_run_day_time ON "job_run" (job_id, target_date, scope_key, analysis_at DESC);
CREATE INDEX IF NOT EXISTS job_run_account_date ON "job_run" (account_id, target_date DESC, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS job_run_dispatch_no_unique ON "job_run" (dispatch_scope, dispatch_no) WHERE (dispatch_scope IS NOT NULL);
CREATE INDEX IF NOT EXISTS job_run_job_date ON "job_run" (job_id, target_date DESC, id DESC);
CREATE INDEX IF NOT EXISTS job_run_prompt_revision ON "job_run" (prompt_revision_id) WHERE (prompt_revision_id IS NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS job_run_session_unique ON "job_run" (session_id) WHERE (session_id IS NOT NULL);

CREATE TABLE IF NOT EXISTS "job_run_output" (
  "id" INTEGER,
  "job_id" INTEGER,
  "run_id" INTEGER,
  "session_id" INTEGER,
  "output_type" TEXT,
  "target_date" TEXT,
  "markdown" TEXT,
  "sha256" TEXT,
  "status" TEXT,
  "source" TEXT,
  "supersedes_output_id" INTEGER,
  "strategy_change_seq" INTEGER,
  "strategy_snapshot_hash" TEXT,
  "created_at" TEXT,
  "account_id" INTEGER,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS job_run_output_job_date ON "job_run_output" (job_id, target_date DESC, id DESC);
CREATE INDEX IF NOT EXISTS job_run_output_run ON "job_run_output" (run_id, id DESC) WHERE (run_id IS NOT NULL);

-- data_job_run holds execution records of datasource pulls (job_definition.job_type
-- = 'datasource'). Agent and ops runs stay in job_run so both streams keep their
-- own #1-based numbering.
CREATE TABLE IF NOT EXISTS "data_job_run" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "job_id" INTEGER NOT NULL,
  "job_code" TEXT NOT NULL,
  "target_date" TEXT,
  "trigger_kind" TEXT NOT NULL DEFAULT 'scheduled',
  "scheduled_for" TEXT,
  "status" TEXT NOT NULL DEFAULT 'running',
  "attempt_count" INTEGER NOT NULL DEFAULT 1,
  "log" TEXT,
  "artifacts" TEXT,
  "data_gaps" TEXT,
  "triggered_by_agent_run_id" INTEGER,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT NOT NULL,
  "updated_at" TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_data_job_run_code_date ON "data_job_run" (job_code, target_date);
CREATE INDEX IF NOT EXISTS idx_data_job_run_status ON "data_job_run" (status);
CREATE INDEX IF NOT EXISTS idx_data_job_run_created ON "data_job_run" (created_at DESC);

-- scheduler_sequence_next restarts run numbering after ResetTaskRuns. Existing
-- databases keep the legacy INTEGER PRIMARY KEY tables, which never populate
-- sqlite_sequence, so the next id is stored explicitly per run table.
CREATE TABLE IF NOT EXISTS "scheduler_sequence_next" (
  "name" TEXT PRIMARY KEY,
  "next_id" INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS "job_worker_status" (
  "code" TEXT,
  "status" TEXT,
  "trade_date" TEXT,
  "last_tick_at" TEXT,
  "last_summary" TEXT,
  "error" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("code")
);

CREATE TABLE IF NOT EXISTS "llm_model" (
  "id" INTEGER,
  "provider_id" INTEGER,
  "model_key" TEXT,
  "name" TEXT,
  "input_modalities" TEXT,
  "reasoning" INTEGER,
  "context_window" INTEGER,
  "max_tokens" INTEGER,
  "enabled" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS llm_model_provider_id_model_key_key ON "llm_model" (provider_id, model_key);

-- Synthetic diagnostics only. No credentials, raw completions or business data.
CREATE TABLE IF NOT EXISTS research_evaluation (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  model_id INTEGER NOT NULL,
  suite_hash TEXT NOT NULL,
  checked_at TEXT NOT NULL,
  report_json TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS research_shadow (
  run_id INTEGER PRIMARY KEY,
  manifest_ref TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS research_case_link (
  run_id INTEGER NOT NULL,
  claim_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  fact_version TEXT NOT NULL,
  decision TEXT NOT NULL,
  cutoff TEXT NOT NULL,
  PRIMARY KEY(run_id,claim_id)
);
CREATE INDEX IF NOT EXISTS research_case_source ON research_case_link(claim_id,run_id);

-- Audit-only. Never execute serialized settings or replay notifications.
CREATE TABLE IF NOT EXISTS research_checkpoint (
  digest TEXT PRIMARY KEY,
  created_at TEXT NOT NULL,
  manifest TEXT NOT NULL
);

-- Coalesced outbox: advancing done never clears a newer arrival.
CREATE TABLE IF NOT EXISTS research_watermark (
  singleton INTEGER PRIMARY KEY CHECK(singleton=1),
  requested INTEGER NOT NULL DEFAULT 0,
  done INTEGER NOT NULL DEFAULT 0,
  checked_at TEXT,
  issue TEXT
);
INSERT OR IGNORE INTO research_watermark(singleton) VALUES(1);
CREATE TRIGGER IF NOT EXISTS research_data_arrived AFTER UPDATE OF finished_at ON data_job_run
WHEN NEW.finished_at IS NOT NULL AND NEW.finished_at IS NOT OLD.finished_at
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;
CREATE TRIGGER IF NOT EXISTS research_run_finished AFTER UPDATE OF finished_at ON job_run
WHEN NEW.finished_at IS NOT NULL AND NEW.finished_at IS NOT OLD.finished_at
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;

CREATE TABLE IF NOT EXISTS research_claim (
  claim_id TEXT PRIMARY KEY,
  run_id INTEGER NOT NULL,
  domain TEXT NOT NULL,
  for_date TEXT NOT NULL,
  published_at TEXT NOT NULL,
  body TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS research_claim_run ON research_claim(run_id);
CREATE TABLE IF NOT EXISTS research_outcome (
  claim_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  status TEXT NOT NULL,
  fact_version TEXT NOT NULL,
  evaluator TEXT NOT NULL,
  observed_at TEXT NOT NULL,
  body TEXT NOT NULL,
  PRIMARY KEY(claim_id,revision)
);

CREATE TABLE IF NOT EXISTS research_trial (
  lesson_id TEXT PRIMARY KEY,
  locked_at TEXT NOT NULL,
  plan_json TEXT NOT NULL,
  source_json TEXT NOT NULL,
  scope TEXT NOT NULL,
  method TEXT NOT NULL,
  UNIQUE(scope,method)
);
CREATE TABLE IF NOT EXISTS research_pair (
  lesson_id TEXT NOT NULL,
  cluster TEXT NOT NULL,
  claim_id TEXT NOT NULL,
  decided_at TEXT NOT NULL,
  baseline_pct REAL NOT NULL,
  shadow_pct REAL NOT NULL,
  PRIMARY KEY(lesson_id,cluster)
);

CREATE TABLE IF NOT EXISTS research_trial_event (
  lesson_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  changed_at TEXT NOT NULL,
  state TEXT NOT NULL,
  reason TEXT NOT NULL,
  validation_json TEXT NOT NULL,
  PRIMARY KEY(lesson_id,revision)
);

CREATE TABLE IF NOT EXISTS "llm_provider" (
  "id" INTEGER,
  "provider_key" TEXT,
  "name" TEXT,
  "api_protocol" TEXT,
  "base_url" TEXT,
  "api_key" TEXT,
  "enabled" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS llm_provider_provider_key_key ON "llm_provider" (provider_key);

CREATE TABLE IF NOT EXISTS "llm_setting" (
  "singleton" INTEGER,
  "active_model_id" INTEGER,
  "updated_at" TEXT,
  PRIMARY KEY ("singleton")
);

CREATE TABLE IF NOT EXISTS "market_analysis_result" (
  "run_id" INTEGER,
  "kind" TEXT,
  "commentary_json" TEXT,
  "indices_json" TEXT,
  "recap_json" TEXT,
  "preopen_diff_json" TEXT,
  "baseline_run_id" INTEGER,
  "gaps_json" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("run_id")
);

CREATE TABLE IF NOT EXISTS "market_board" (
  "instrument_id" INTEGER,
  "board_type" TEXT,
  "source" TEXT,
  "source_updated_at" TEXT,
  "active" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("instrument_id")
);
CREATE INDEX IF NOT EXISTS market_board_type_active ON "market_board" (board_type, active);

CREATE TABLE IF NOT EXISTS "market_concept" (
  "id" INTEGER,
  "source" TEXT,
  "source_code" TEXT,
  "instrument_id" INTEGER,
  "name" TEXT,
  "status" TEXT,
  "source_updated_at" TEXT,
  "last_catalog_batch" TEXT,
  "notes" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_concept_instrument_idx ON "market_concept" (instrument_id);
CREATE UNIQUE INDEX IF NOT EXISTS market_concept_source_source_code_key ON "market_concept" (source, source_code);
CREATE INDEX IF NOT EXISTS market_concept_status_idx ON "market_concept" (source, status);

CREATE TABLE IF NOT EXISTS "market_concept_snapshot" (
  "id" INTEGER,
  "concept_id" INTEGER,
  "fetch_run_id" INTEGER,
  "observed_at" TEXT,
  "available_at" TEXT,
  "effective_date" TEXT,
  "content_sha256" TEXT,
  "member_count" INTEGER,
  "revision_no" INTEGER,
  "notes" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_concept_snapshot_available_idx ON "market_concept_snapshot" (available_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS market_concept_snapshot_concept_id_observed_at_content_sha2_key ON "market_concept_snapshot" (concept_id, observed_at, content_sha256);
CREATE INDEX IF NOT EXISTS market_concept_snapshot_lookup_idx ON "market_concept_snapshot" (concept_id, available_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS "market_corporate_action_sync_state" (
  "instrument_id" INTEGER,
  "last_checked_at" TEXT,
  "latest_ex_date" TEXT,
  "status" TEXT,
  "last_error" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("instrument_id")
);

CREATE TABLE IF NOT EXISTS "market_factor_series" (
  "id" INTEGER,
  "series_code" TEXT,
  "commodity_code" TEXT,
  "market" TEXT,
  "metric_code" TEXT,
  "frequency" TEXT,
  "unit" TEXT,
  "source" TEXT,
  "source_timezone" TEXT,
  "revision_policy" TEXT,
  "active" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_factor_series_lookup_idx ON "market_factor_series" (commodity_code, metric_code, active);
CREATE UNIQUE INDEX IF NOT EXISTS market_factor_series_series_code_key ON "market_factor_series" (series_code);

CREATE TABLE IF NOT EXISTS "market_fetch_run" (
  "id" INTEGER,
  "job_run_id" INTEGER,
  "channel" TEXT,
  "scope" TEXT,
  "rows_written" INTEGER,
  "degraded_from" TEXT,
  "gaps" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS company_disclosure (
  id INTEGER PRIMARY KEY,
  code TEXT NOT NULL,
  notice_id TEXT NOT NULL,
  disclosure_day TEXT NOT NULL,
  title TEXT NOT NULL,
  source_url TEXT NOT NULL,
  kind TEXT NOT NULL,
  report_period TEXT NOT NULL,
  fetched_at TEXT NOT NULL,
  fetch_run_id INTEGER NOT NULL,
  financial_run_id INTEGER,
  UNIQUE(code,notice_id,disclosure_day,title,source_url)
);
CREATE INDEX IF NOT EXISTS disclosure_day_kind ON company_disclosure(disclosure_day,kind,code);
CREATE INDEX IF NOT EXISTS disclosure_stock_day ON company_disclosure(code,disclosure_day);

CREATE TABLE IF NOT EXISTS disclosure_text (
  disclosure_id INTEGER PRIMARY KEY REFERENCES company_disclosure(id),
  pdf_ref TEXT NOT NULL,
  text_ref TEXT NOT NULL,
  page_count INTEGER NOT NULL,
  fetched_at TEXT NOT NULL,
  fetch_run_id INTEGER NOT NULL
);

CREATE TRIGGER IF NOT EXISTS research_notice_arrived AFTER INSERT ON company_disclosure
WHEN EXISTS(SELECT 1 FROM research_claim WHERE domain='disclosure_shadow')
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;
CREATE TRIGGER IF NOT EXISTS research_notice_changed AFTER UPDATE ON company_disclosure
WHEN EXISTS(SELECT 1 FROM research_claim WHERE domain='disclosure_shadow')
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;
CREATE TRIGGER IF NOT EXISTS research_text_arrived AFTER INSERT ON disclosure_text
WHEN EXISTS(SELECT 1 FROM research_claim WHERE domain='disclosure_shadow')
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;
CREATE TRIGGER IF NOT EXISTS research_text_changed AFTER UPDATE ON disclosure_text
WHEN EXISTS(SELECT 1 FROM research_claim WHERE domain='disclosure_shadow')
BEGIN UPDATE research_watermark SET requested=requested+1 WHERE singleton=1; END;

CREATE TABLE IF NOT EXISTS research_web_source (
  id INTEGER PRIMARY KEY,
  code TEXT NOT NULL,
  topic TEXT NOT NULL,
  title TEXT NOT NULL,
  excerpt TEXT NOT NULL,
  url TEXT NOT NULL,
  published_at TEXT NOT NULL,
  fetched_at TEXT NOT NULL,
  fetch_run_id INTEGER NOT NULL,
  UNIQUE(code,url,published_at,excerpt)
);
CREATE INDEX IF NOT EXISTS research_web_by_stock ON research_web_source(code,published_at);

CREATE TABLE IF NOT EXISTS "market_futures_contract" (
  "instrument_id" INTEGER,
  "exchange" TEXT,
  "commodity_code" TEXT,
  "contract_kind" TEXT,
  "contract_month" TEXT,
  "multiplier" REAL,
  "price_unit" TEXT,
  "currency" TEXT,
  "last_trade_date" TEXT,
  "source" TEXT,
  "raw_summary" TEXT,
  "updated_at" TEXT,
  "tick_size" REAL,
  "listed_date" TEXT,
  "end_date" TEXT,
  "external_code" TEXT,
  "trade_unit" TEXT,
  "source_as_of" TEXT,
  PRIMARY KEY ("instrument_id")
);
CREATE INDEX IF NOT EXISTS market_futures_contract_commodity_idx ON "market_futures_contract" (commodity_code, exchange, contract_month);

CREATE TABLE IF NOT EXISTS "market_futures_contract_exclusion" (
  "code" TEXT,
  "exchange" TEXT,
  "product_code" TEXT,
  "reason" TEXT,
  "created_by" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("code")
);
CREATE INDEX IF NOT EXISTS market_futures_contract_exclusion_created_idx ON "market_futures_contract_exclusion" (created_at DESC);

CREATE TABLE IF NOT EXISTS "market_futures_roll" (
  "continuous_instrument_id" INTEGER,
  "trade_date" TEXT,
  "underlying_instrument_id" INTEGER,
  "roll_reason" TEXT,
  "method_code" TEXT,
  "adjustment_factor" REAL,
  "source" TEXT,
  "raw_summary" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("continuous_instrument_id", "trade_date", "method_code")
);
CREATE INDEX IF NOT EXISTS market_futures_roll_underlying_idx ON "market_futures_roll" (underlying_instrument_id, trade_date);

CREATE TABLE IF NOT EXISTS "market_instrument" (
  "id" INTEGER,
  "code" TEXT,
  "name" TEXT,
  "kind" TEXT,
  "sector_code" TEXT,
  "created_at" TEXT,
  "ticker" TEXT,
  "exchange" TEXT,
  "source_asset_type" TEXT,
  "currency" TEXT,
  "lifecycle_status" TEXT,
  "capabilities" TEXT,
  "source_updated_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS instrument_code_key ON "market_instrument" (code);
CREATE INDEX IF NOT EXISTS market_instrument_kind_status_idx ON "market_instrument" (kind, lifecycle_status);
CREATE INDEX IF NOT EXISTS market_instrument_name_idx ON "market_instrument" (name);
CREATE INDEX IF NOT EXISTS market_instrument_ticker_idx ON "market_instrument" (ticker);

CREATE TABLE IF NOT EXISTS "market_instrument_alias" (
  "instrument_id" INTEGER,
  "alias" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("instrument_id", "alias")
);
CREATE INDEX IF NOT EXISTS market_instrument_alias_lookup ON "market_instrument_alias" (alias);

CREATE TABLE IF NOT EXISTS "market_limit_ladder_snapshot" (
  "id" INTEGER,
  "target_date" TEXT,
  "coverage_start" TEXT,
  "coverage_end" TEXT,
  "ladder" TEXT,
  "source_sha256" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS market_limit_ladder_snapshot_target_date_source_sha256_key ON "market_limit_ladder_snapshot" (target_date, source_sha256);

CREATE TABLE IF NOT EXISTS "market_news_item" (
  "id" INTEGER,
  "snapshot_id" INTEGER,
  "title" TEXT,
  "summary" TEXT,
  "category" TEXT,
  "scope" TEXT,
  "direction" TEXT,
  "impact_level" TEXT,
  "relation_type" TEXT,
  "source_level" TEXT,
  "source_name" TEXT,
  "source_url" TEXT,
  "published_at" TEXT,
  "fetched_at" TEXT,
  "facts" TEXT,
  "impact_note" TEXT,
  "expires_at" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_news_item_snapshot_idx ON "market_news_item" (snapshot_id, impact_level, id);

CREATE TABLE IF NOT EXISTS "market_news_item_instrument" (
  "item_id" INTEGER,
  "instrument_id" INTEGER,
  PRIMARY KEY ("item_id", "instrument_id")
);
CREATE INDEX IF NOT EXISTS market_news_item_instrument_idx ON "market_news_item_instrument" (instrument_id, item_id);

CREATE TABLE IF NOT EXISTS "market_news_snapshot" (
  "id" INTEGER,
  "target_date" TEXT,
  "captured_at" TEXT,
  "status" TEXT,
  "market_bias" TEXT,
  "summary" TEXT,
  "checked_codes" TEXT,
  "gaps" TEXT,
  "run_id" INTEGER,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_news_snapshot_date_idx ON "market_news_snapshot" (target_date DESC, captured_at DESC, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS market_news_snapshot_run_idx ON "market_news_snapshot" (run_id);

CREATE TABLE IF NOT EXISTS "market_special_sync_run" (
  "id" INTEGER,
  "job_run_id" INTEGER,
  "dataset" TEXT,
  "target_date" TEXT,
  "status" TEXT,
  "completed_pages" INTEGER,
  "total_pages" INTEGER,
  "row_count" INTEGER,
  "gaps" TEXT,
  "source_time" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS market_special_sync_run_date ON "market_special_sync_run" (target_date DESC, dataset, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS market_special_sync_run_job_dataset ON "market_special_sync_run" (job_run_id, dataset) WHERE (job_run_id IS NOT NULL);

CREATE TABLE IF NOT EXISTS "market_trading_day" (
  "trade_date" TEXT,
  "is_open" INTEGER,
  "source" TEXT,
  "fetched_at" TEXT,
  PRIMARY KEY ("trade_date")
);

CREATE TABLE IF NOT EXISTS "model_call_slot" (
  "id" INTEGER,
  "holder" TEXT,
  "acquired_at" TEXT,
  "expires_at" TEXT,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "notification_delivery" (
  "id" INTEGER,
  "output_id" INTEGER,
  "kind" TEXT,
  "channel_revision" INTEGER,
  "content" TEXT,
  "status" TEXT,
  "attempts" INTEGER,
  "next_attempt_at" TEXT,
  "lease_until" TEXT,
  "error" TEXT,
  "created_at" TEXT,
  "sent_at" TEXT,
  "channel" TEXT,
  "intraday_risk_id" INTEGER,
  "account_id" INTEGER,
  "event_key" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS notification_delivery_account_idx ON "notification_delivery" (account_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS notification_delivery_event_key ON "notification_delivery" (event_key) WHERE (event_key IS NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS notification_delivery_output_id_key ON "notification_delivery" (output_id);
CREATE INDEX IF NOT EXISTS notification_delivery_status_page ON "notification_delivery" (status, id DESC);

CREATE TABLE IF NOT EXISTS "notification_setting" (
  "singleton" INTEGER,
  "enabled" INTEGER,
  "webhook" TEXT,
  "sign_secret" TEXT,
  "revision" INTEGER,
  "updated_at" TEXT,
  "job_codes" TEXT,
  "personal_enabled" INTEGER,
  "personal_webhook" TEXT,
  "personal_sign_secret" TEXT,
  "strategy_enabled" INTEGER,
  "strategy_webhook" TEXT,
  "strategy_sign_secret" TEXT,
  "personal_revision" INTEGER,
  "strategy_revision" INTEGER,
  "alert_codes" TEXT,
  PRIMARY KEY ("singleton")
);

CREATE TABLE IF NOT EXISTS "pool_attention_entry" (
  "instrument_id" INTEGER,
  "source_job" TEXT,
  "status" TEXT,
  "reason" TEXT,
  "missing_signals" TEXT,
  "valid_from" TEXT,
  "valid_until" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  "id" INTEGER,
  "source_type" TEXT,
  "strategy_code" TEXT,
  "source_evaluation_run_id" INTEGER,
  "last_evaluated_at" TEXT,
  "data_date" TEXT,
  "stale_reason" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS pool_attention_entry_id_unique ON "pool_attention_entry" (id);

CREATE TABLE IF NOT EXISTS "pool_membership" (
  "id" INTEGER,
  "instrument_id" INTEGER,
  "pool" TEXT,
  "role" TEXT,
  "tags" TEXT,
  "effective_from" TEXT,
  "effective_to" TEXT,
  "note" TEXT,
  "stock_character" TEXT,
  "stage" TEXT,
  "evaluation_summary" TEXT,
  "evaluation_session_id" INTEGER,
  "stock_character_profile" TEXT,
  "profile_as_of" TEXT,
  "profile_calculation_version" TEXT,
  "profile_input_sha256" TEXT,
  "management_mode" TEXT,
  "exit_reason" TEXT,
  "special_attention" INTEGER,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS pool_membership_instrument_id_pool_effective_from_key ON "pool_membership" (instrument_id, pool, effective_from);
CREATE UNIQUE INDEX IF NOT EXISTS pool_membership_one_current_role ON "pool_membership" (instrument_id) WHERE (effective_to IS NULL);

CREATE TABLE IF NOT EXISTS "pool_review_result" (
  "run_id" INTEGER,
  "scope_type" TEXT,
  "scope_agent_id" INTEGER,
  "summary_json" TEXT,
  "entries_json" TEXT,
  "gaps_json" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("run_id")
);

CREATE TABLE IF NOT EXISTS "portfolio_account" (
  "id" INTEGER,
  "name" TEXT,
  "status" TEXT,
  "created_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS portfolio_account_name_key ON "portfolio_account" (name);

CREATE TABLE IF NOT EXISTS "portfolio_position" (
  "instrument_id" INTEGER,
  "quantity" REAL,
  "cost_price" REAL,
  "cost_basis" TEXT,
  "opened_at" TEXT,
  "updated_at" TEXT,
  "pending_realized_pnl" REAL,
  "entry_signal_type" TEXT,
  "strategy_code" TEXT,
  "strategy_runtime_version" INTEGER,
  "entry_signal_id" INTEGER,
  "fallback_strategy_code" TEXT,
  "exit_policy_mode" TEXT,
  "account_id" INTEGER,
  PRIMARY KEY ("account_id", "instrument_id")
);

CREATE TABLE IF NOT EXISTS "run_timeline_event" (
  "id" INTEGER,
  "run_id" INTEGER,
  "branch_id" TEXT,
  "stage" TEXT,
  "attempt" INTEGER,
  "seq" INTEGER,
  "kind" TEXT,
  "name" TEXT,
  "status" TEXT,
  "duration_ms" INTEGER,
  "payload" TEXT,
  "occurred_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS run_timeline_event_run_time ON "run_timeline_event" (run_id, occurred_at);

CREATE TABLE IF NOT EXISTS "scheduler_heartbeat" (
  "scope" TEXT,
  "status" TEXT,
  "last_tick_at" TEXT,
  "last_summary" TEXT,
  "error" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("scope")
);

CREATE TABLE IF NOT EXISTS "schema_migrations" (
  "version" INTEGER,
  "name" TEXT,
  "sha256" TEXT,
  "applied_at" TEXT,
  PRIMARY KEY ("version")
);

CREATE TABLE IF NOT EXISTS "sector_analysis_result" (
  "run_id" INTEGER,
  "market_context_run_id" INTEGER,
  "branches_json" TEXT,
  "pool_receipts_json" TEXT,
  "gaps_json" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("run_id")
);

CREATE TABLE IF NOT EXISTS "strategy_candidate_shortlist" (
  "source_job_run_id" INTEGER,
  "strategy_code" TEXT,
  "target_date" TEXT,
  "data_date" TEXT,
  "status" TEXT,
  "payload" TEXT,
  "input_hash" TEXT,
  "created_at" TEXT,
  "id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS strategy_candidate_shortlist_date_idx ON "strategy_candidate_shortlist" (target_date, strategy_code);
CREATE UNIQUE INDEX IF NOT EXISTS strategy_candidate_shortlist_run_key ON "strategy_candidate_shortlist" (source_job_run_id);

CREATE TABLE IF NOT EXISTS "strategy_document" (
  "id" INTEGER,
  "code" TEXT,
  "title" TEXT,
  "role" TEXT,
  "injection_order" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  "content" TEXT,
  "sha256" TEXT,
  "job_code" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS strategy_document_code_key ON "strategy_document" (code);
CREATE INDEX IF NOT EXISTS strategy_document_injection ON "strategy_document" (injection_order, id);
CREATE UNIQUE INDEX IF NOT EXISTS strategy_document_job_code_unique ON "strategy_document" (job_code) WHERE (job_code IS NOT NULL);

CREATE TABLE IF NOT EXISTS "strategy_entry_signal" (
  "id" INTEGER,
  "run_id" INTEGER,
  "strategy_code" TEXT,
  "instrument_id" INTEGER,
  "signal_status" TEXT,
  "trigger_kind" TEXT,
  "trigger_price_lower" REAL,
  "trigger_price_upper" REAL,
  "invalidation" TEXT,
  "reason" TEXT,
  "evidence" TEXT,
  "missing_signals" TEXT,
  "valid_from" TEXT,
  "valid_until" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS strategy_entry_signal_run_id_instrument_id_key ON "strategy_entry_signal" (run_id, instrument_id);
CREATE INDEX IF NOT EXISTS strategy_entry_signal_strategy_date_idx ON "strategy_entry_signal" (strategy_code, valid_from DESC, instrument_id);

CREATE TABLE IF NOT EXISTS "strategy_evaluation_run" (
  "id" INTEGER,
  "strategy_code" TEXT,
  "phase" TEXT,
  "target_date" TEXT,
  "data_date" TEXT,
  "evaluator_code" TEXT,
  "evaluator_version" INTEGER,
  "strategy_runtime_version" INTEGER,
  "strategy_snapshot_hash" TEXT,
  "input_fingerprint" TEXT,
  "status" TEXT,
  "requested_by_job_run_id" INTEGER,
  "reused_from_run_id" INTEGER,
  "coverage" TEXT,
  "gaps" TEXT,
  "started_at" TEXT,
  "finished_at" TEXT,
  "created_at" TEXT,
  "result" TEXT,
  "attempt_count" INTEGER,
  "last_requested_at" TEXT,
  "account_id" INTEGER,
  "source_run_ref" TEXT,
  "source_task_code" TEXT,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS strategy_evaluation_run_account_lookup_idx ON "strategy_evaluation_run" (account_id, strategy_code, phase, target_date DESC, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS strategy_evaluation_run_id_strategy_code_key ON "strategy_evaluation_run" (id, strategy_code);
CREATE INDEX IF NOT EXISTS strategy_evaluation_run_lookup_idx ON "strategy_evaluation_run" (strategy_code, phase, target_date DESC, created_at DESC);

CREATE TABLE IF NOT EXISTS "system_setting" (
  "singleton" INTEGER,
  "hithink_api_key" TEXT,
  "updated_at" TEXT,
  "memory_policy" TEXT,
  PRIMARY KEY ("singleton")
);

CREATE TABLE IF NOT EXISTS "task_submission" (
  "id" INTEGER,
  "run_id" INTEGER,
  "task_code" TEXT,
  "branch_id" TEXT,
  "stage" TEXT,
  "schema_version" TEXT,
  "version_no" INTEGER,
  "agent_id" INTEGER,
  "agent_version_id" INTEGER,
  "model_id" INTEGER,
  "content" TEXT,
  "digest" TEXT,
  "received_at" TEXT,
  "agent_branch_id" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS task_submission_current_unique ON "task_submission" (run_id, branch_id, stage, schema_version, version_no);

CREATE TABLE IF NOT EXISTS "vendor_rate_slot" (
  "vendor" TEXT,
  "last_release_at" TEXT,
  PRIMARY KEY ("vendor")
);

CREATE TABLE IF NOT EXISTS "volume_snapshot" (
  "id" INTEGER,
  "path" TEXT,
  "created_at" TEXT,
  "manifest" TEXT,
  "kind" TEXT,
  PRIMARY KEY ("id")
);

CREATE TABLE IF NOT EXISTS "watch_research_result" (
  "run_id" INTEGER,
  "watch_item_id" INTEGER,
  "instrument_code" TEXT,
  "question" TEXT,
  "branches_json" TEXT,
  "gaps_json" TEXT,
  "created_at" TEXT,
  PRIMARY KEY ("run_id")
);

CREATE TABLE IF NOT EXISTS "workbench_pool_entry" (
  "id" INTEGER,
  "pool" TEXT,
  "instrument_code" TEXT,
  "agent_id" INTEGER,
  "agent_version_id" INTEGER,
  "source_run_id" INTEGER,
  "source_ref" TEXT,
  "entry_date" TEXT,
  "review_owner" TEXT,
  "status" TEXT,
  "evidence" TEXT,
  "invalidation" TEXT,
  "invalidated_by_ref" TEXT,
  "invalidated_reason" TEXT,
  "last_reviewed_at" TEXT,
  "reviewed_by_agent_id" INTEGER,
  "created_at" TEXT,
  "updated_at" TEXT,
  "review_baseline_version_id" INTEGER,
  "entry_origin" TEXT,
  "adopted_from_run_id" INTEGER,
  "adopted_branch_id" TEXT,
  "adopted_submission_id" INTEGER,
  PRIMARY KEY ("id")
);
CREATE INDEX IF NOT EXISTS workbench_pool_entry_instrument_idx ON "workbench_pool_entry" (pool, instrument_code, status);
CREATE UNIQUE INDEX IF NOT EXISTS workbench_pool_entry_pool_instrument_code_source_ref_key ON "workbench_pool_entry" (pool, instrument_code, source_ref);
CREATE INDEX IF NOT EXISTS workbench_pool_entry_review_idx ON "workbench_pool_entry" (status, review_owner, entry_date DESC, id DESC);

CREATE TABLE IF NOT EXISTS "workbench_watch_item" (
  "id" INTEGER,
  "instrument_code" TEXT,
  "note" TEXT,
  "active" INTEGER,
  "daily_enabled" INTEGER,
  "daily_agent_ids" TEXT,
  "added_at" TEXT,
  "removed_at" TEXT,
  "updated_at" TEXT,
  PRIMARY KEY ("id")
);
CREATE UNIQUE INDEX IF NOT EXISTS workbench_watch_item_active_key ON "workbench_watch_item" (lower(instrument_code)) WHERE active;
CREATE INDEX IF NOT EXISTS workbench_watch_item_daily_idx ON "workbench_watch_item" (daily_enabled) WHERE active;

-- 周期研究（原主题研究）：主题/分支配置、主题标的、每日零 Token 硬算面板、周度/异动周期档案及历史兼容表。
-- 口径见 specs/周期研究升级/评审说明.md。
CREATE TABLE IF NOT EXISTS "research_topic" (
  "code" TEXT PRIMARY KEY,
  "job_code" TEXT NOT NULL,
  "branch_id" TEXT NOT NULL DEFAULT 'main',
  "category" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "industry_index_code" TEXT NOT NULL DEFAULT '',
  "commodity_codes_json" TEXT NOT NULL DEFAULT '[]',
  "focus_prompt" TEXT NOT NULL DEFAULT '',
  "driver_mode" TEXT NOT NULL DEFAULT 'futures',
  "spread_formula" TEXT NOT NULL DEFAULT '',
  "config_json" TEXT NOT NULL DEFAULT '{}',
  "enabled" INTEGER NOT NULL DEFAULT 1,
  "sort_order" INTEGER NOT NULL DEFAULT 0,
  "created_at" TEXT NOT NULL DEFAULT (datetime('now')),
  "updated_at" TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS research_topic_job_idx ON "research_topic" (job_code, enabled, sort_order);

CREATE TABLE IF NOT EXISTS "research_topic_symbol" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "topic_code" TEXT NOT NULL,
  "symbol_code" TEXT NOT NULL,
  "symbol_name" TEXT NOT NULL,
  "industry_code" TEXT NOT NULL DEFAULT '',
  "anchor_type" TEXT NOT NULL DEFAULT 'none',
  "anchor_note" TEXT NOT NULL DEFAULT '',
  "chain_role" TEXT NOT NULL DEFAULT 'integrated_leader',
  "tradable" INTEGER NOT NULL DEFAULT 1,
  "sort_order" INTEGER NOT NULL DEFAULT 0,
  UNIQUE ("topic_code", "symbol_code")
);
CREATE INDEX IF NOT EXISTS research_topic_symbol_topic_idx ON "research_topic_symbol" (topic_code, sort_order);

-- 同一指标同一期允许发布修订，旧版本按首次入库时间回放。
CREATE TABLE IF NOT EXISTS industry_observation (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  topic_code TEXT NOT NULL,
  indicator TEXT NOT NULL,
  period_end TEXT NOT NULL,
  period_label TEXT NOT NULL,
  value REAL NOT NULL,
  unit TEXT NOT NULL,
  source TEXT NOT NULL,
  source_url TEXT NOT NULL,
  published_on TEXT NOT NULL,
  fetched_at TEXT NOT NULL,
  content_ref TEXT NOT NULL,
  run_id INTEGER NOT NULL,
  change_label TEXT NOT NULL DEFAULT '',
  change_pct REAL,
  UNIQUE(topic_code, indicator, period_end, source, run_id)
);

-- 行业补采保留每篇报道的出处及核对片段。事件没有数值，运行号指向研究任务。
CREATE TABLE IF NOT EXISTS industry_supplement (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  topic_code TEXT NOT NULL,
  indicator TEXT NOT NULL,
  period_end TEXT NOT NULL,
  period_label TEXT NOT NULL,
  value REAL,
  unit TEXT NOT NULL,
  excerpt TEXT NOT NULL,
  source TEXT NOT NULL,
  source_url TEXT NOT NULL,
  published_on TEXT NOT NULL,
  fetched_at TEXT NOT NULL,
  content_ref TEXT NOT NULL,
  run_id INTEGER NOT NULL,
  UNIQUE(topic_code,indicator,period_end,source_url,content_ref)
);

CREATE TABLE IF NOT EXISTS "cyclical_daily_metrics" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "topic_code" TEXT NOT NULL,
  "trade_date" TEXT NOT NULL,
  "driver_mode" TEXT NOT NULL DEFAULT 'futures',
  "commodity_code" TEXT NOT NULL DEFAULT '',
  "commodity_close" REAL,
  "commodity_ret_5d" REAL,
  "commodity_ret_20d" REAL,
  "commodity_ret_60d" REAL,
  "commodity_pct_rank" REAL,
  "window_days" INTEGER NOT NULL DEFAULT 0,
  "term_structure" TEXT NOT NULL DEFAULT 'unknown',
  "roll_yield_annual" REAL,
  "spread_label" TEXT NOT NULL DEFAULT '',
  "spread_value" REAL,
  "spread_delta_20d" REAL,
  "spread_pct_rank" REAL,
  "spread_trend" TEXT NOT NULL DEFAULT '',
  "divergence_state" TEXT NOT NULL DEFAULT 'unknown',
  "divergence_20d" REAL,
  "industry_ret_20d" REAL,
  "signals_json" TEXT NOT NULL DEFAULT '[]',
  "metrics_json" TEXT NOT NULL DEFAULT '{}',
  "data_gaps_json" TEXT NOT NULL DEFAULT '[]',
  "computed_at" TEXT NOT NULL DEFAULT (datetime('now')),
  UNIQUE ("topic_code", "trade_date")
);
CREATE INDEX IF NOT EXISTS cyclical_daily_metrics_date_idx ON "cyclical_daily_metrics" (trade_date DESC, topic_code);

CREATE TABLE IF NOT EXISTS "cyclical_cycle_report" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "topic_code" TEXT NOT NULL,
  "trade_date" TEXT NOT NULL,
  "run_id" INTEGER NOT NULL DEFAULT 0,
  "revision_no" INTEGER NOT NULL DEFAULT 1,
  "trigger_kind" TEXT NOT NULL DEFAULT 'weekly',
  "cycle_stage" TEXT NOT NULL DEFAULT 'uncertain',
  "profit_transmission_md" TEXT NOT NULL DEFAULT '',
  "weekly_delta_md" TEXT NOT NULL DEFAULT '',
  "core_hypothesis" TEXT NOT NULL DEFAULT '',
  "counter_evidence" TEXT NOT NULL DEFAULT '',
  "falsification_triggers_json" TEXT NOT NULL DEFAULT '[]',
  "value_handoff_json" TEXT NOT NULL DEFAULT '{}',
  "symbols_json" TEXT NOT NULL DEFAULT '[]',
  "summary_md" TEXT NOT NULL DEFAULT '',
  "data_gaps_json" TEXT NOT NULL DEFAULT '[]',
  "evidence_refs_json" TEXT NOT NULL DEFAULT '[]',
  "created_at" TEXT NOT NULL DEFAULT (datetime('now')),
  UNIQUE ("topic_code", "trade_date", "revision_no")
);
CREATE INDEX IF NOT EXISTS cyclical_cycle_report_topic_date_idx ON "cyclical_cycle_report" (topic_code, trade_date DESC, revision_no DESC);

CREATE TABLE IF NOT EXISTS "research_daily_verdict" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "topic_code" TEXT NOT NULL,
  "symbol_code" TEXT NOT NULL,
  "trade_date" TEXT NOT NULL,
  "run_id" INTEGER NOT NULL DEFAULT 0,
  "revision_no" INTEGER NOT NULL DEFAULT 1,
  "close_price" REAL,
  "ma_position" TEXT NOT NULL DEFAULT '',
  "tech_score" INTEGER,
  "recommend_score" INTEGER,
  "verdict" TEXT NOT NULL DEFAULT 'watch',
  "rr_summary" TEXT NOT NULL DEFAULT '',
  "metrics_json" TEXT NOT NULL DEFAULT '{}',
  "four_dims_json" TEXT NOT NULL DEFAULT '{}',
  "summary_md" TEXT NOT NULL DEFAULT '',
  "data_gaps_json" TEXT NOT NULL DEFAULT '[]',
  "created_at" TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS research_daily_verdict_topic_date_idx ON "research_daily_verdict" (topic_code, trade_date, revision_no);
CREATE INDEX IF NOT EXISTS research_daily_verdict_symbol_date_idx ON "research_daily_verdict" (topic_code, symbol_code, trade_date);

CREATE TABLE IF NOT EXISTS "research_daily_digest" (
  "id" INTEGER PRIMARY KEY AUTOINCREMENT,
  "trade_date" TEXT NOT NULL UNIQUE,
  "run_id" INTEGER NOT NULL DEFAULT 0,
  "title" TEXT NOT NULL DEFAULT '',
  "summary_md" TEXT NOT NULL DEFAULT '',
  "highlights_json" TEXT NOT NULL DEFAULT '[]',
  "missing_topics_json" TEXT NOT NULL DEFAULT '[]',
  "mail_status" TEXT NOT NULL DEFAULT 'pending',
  "mail_error" TEXT NOT NULL DEFAULT '',
  "mail_sent_at" TEXT,
  "created_at" TEXT NOT NULL DEFAULT (datetime('now')),
  "updated_at" TEXT NOT NULL DEFAULT (datetime('now'))
);
