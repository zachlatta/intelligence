// Shared TypeScript interfaces for Grimm's browser scripts (grimm_runs.ts and grimm.ts).

export interface GrimmWorkflowStep {
  id?: string;
  title?: string;
  kind?: string;
  outcome?: string;
}

export interface GrimmWorkflowEvent {
  kind?: string;
  at?: string;
  text?: string;
}

export interface GrimmPendingSecret {
  id: string;
  name?: string;
  username?: string;
  purpose?: string;
  multiline?: boolean;
}

/** A secret slot a run proposal declares: metadata only, never a value. */
export interface GrimmSecretSlot {
  name: string;
  purpose?: string;
  username?: string;
  multiline?: boolean;
}

export interface GrimmAskPrefill {
  id: string;
  recommendation?: string;
  note?: string;
  reply_text?: string;
}

export interface GrimmProposalPrefill {
  id: string;
  recommendation?: string;
  note?: string;
  summary?: string;
  host?: string;
  repo?: string;
  input?: string;
}

export interface GrimmWorkflowDep {
  kind?: string;
  id?: string;
  title?: string;
  status?: string;
  state?: string;
}

export interface GrimmWorkflowItem {
  item_key?: string;
  proposal_id?: string;
  proposal_status?: string;
  proposal_operation?: string;
  run_id?: string;
  run_status?: string;
  run_title?: string;
  run_step?: number;
  step_count?: number;
  step_id?: string;
  step_title?: string;
  step_kind?: string;
  run_note?: string;
  run_error?: string;
  run_created_at?: string;
  run_updated_at?: string;
  run_finished_at?: string;
  waiting_on?: string;
  ask_kind?: string;
  ask_event_id?: number | string;
  require_human_signoff?: boolean;
  sent_back?: boolean;
  last_back_reason?: string;
  queue_reason?: string;
  reject_reason?: string;
  withdraw_reason?: string;
  done_summary?: string;
  deliverables?: string[];
  workflow_name?: string;
  host?: string;
  repo?: string;
  summary?: string;
  input?: string;
  created_at?: string;
  decided_at?: string;
  steps?: GrimmWorkflowStep[];
  grimm_events?: GrimmWorkflowEvent[];
  pending_secrets?: GrimmPendingSecret[];
  ask_prefill?: GrimmAskPrefill | null;
  proposal_prefill?: GrimmProposalPrefill | null;
  /** How many secret slots the proposal declares; such a proposal is approved on its own. */
  secret_slot_count?: number;
  /** The proposal's declared secret slots, filled inline on its card when approving. */
  secret_slots?: GrimmSecretSlot[] | null;
  dependencies?: GrimmWorkflowDep[];
  dependents?: GrimmWorkflowDep[];
  mode?: string;
  link_id?: string | number;
  link_status?: string;
  link_reason?: string;
  steer_holder_session_id?: string;
  steer_holder_title?: string;
}

export interface GrimmMessageAttachment {
  itemKey?: string;
  proposalId?: string;
  runId?: string;
  note?: string;
  messageId?: string;
}

export interface GrimmToolDetail {
  type?: string;
  command?: string;
  output?: unknown;
  content?: unknown;
  input?: {
    command?: string;
    description?: string;
    file_path?: string;
    pattern?: string;
    [key: string]: unknown;
  };
  description?: string;
  filePath?: string;
  query?: string;
  [key: string]: unknown;
}

export interface GrimmToolItem {
  type?: string;
  name?: string;
  status?: string;
  error?: unknown;
  text?: string;
  detail?: GrimmToolDetail;
  [key: string]: unknown;
}

export interface GrimmThreadItemData {
  itemKey?: string;
  proposalId?: string;
  runId?: string;
  workflowName?: string;
  host?: string;
  repo?: string;
  stepTitle?: string;
  askEventId?: number | string;
  linkId?: string | number;
  reason?: string;
  note?: string;
  messageId?: string;
  summaries?: string[];
  status?: string;
  output?: string;
  level?: string;
  clientId?: string;
  [key: string]: unknown;
}

export interface GrimmThreadItem {
  item_id: string;
  kind?: string;
  sender?: string;
  from_name?: string;
  to_name?: string;
  body?: string;
  at?: string;
  created_at?: string;
  delivered_at?: string | null;
  data?: GrimmThreadItemData | null;
  item?: GrimmToolItem | null;
  _open?: boolean;
  messageId?: string | number;
}

export interface GrimmSession {
  id?: string;
  status?: string;
  title?: string;
  repo?: string;
  worktree?: string;
  host?: string;
  host_online?: boolean;
  branch?: string;
  workspace_id?: string;
  workspace_error?: string;
  live_workers?: number;
  max_workers?: number;
  container?: boolean;
  container_status?: string;
  container_image?: string;
  container_id?: string;
  container_error?: string;
  manager_provider?: string;
  manager_model?: string;
  manager_thinking?: string;
  manager_service_tier?: string; // a codex manager's speed (priority, ultrafast); "" is the default
  manager_login?: string;
  manager_state?: string;
  manager_error?: string;
  manager_turn_at?: string;
  manager_agent_id?: string;
  manager_turns?: number | null;
  pending_updates?: number;
}

export interface GrimmWorker {
  name: string;
  role: string;
  status: string;
  provider: string;
  model: string;
  login?: string;
  long_window?: string;
  score?: number | null;
  task?: string;
  turn_at?: string;
  created_at?: string;
  agent_id?: string;
  parent?: string | null;
  depth?: number;
  hire_budget?: number; // hires its subtree may still make
  hire_budget_granted?: number; // the hire budget it was given (ctl hire --budget)
  last_response?: string;
  activity?: GrimmToolItem | null;
  host?: string;
  requires_attention?: boolean;
  attention_reason?: string;
  finished_at?: string | null;
  archived_at?: string | null;
  archive_reason?: string;
}

// One line of a thread update, filed under the worker or run it is about (grimm_update_subjects).
export interface GrimmUpdateSubject {
  item_id: string;
  wakeup_id?: number;
  worker?: string | null;
  run_id?: string | null;
  summary?: string;
  at?: string;
}

export interface GrimmDirective {
  seq: number;
  text: string;
}

export interface GrimmQuotaCandidate {
  provider: string;
  model: string;
  thinking?: string;
  login?: string;
  long_window?: string;
  eligible?: boolean;
  remaining_pct?: number | null;
  expected_remaining_pct?: number | null;
  score?: number | null;
  spread_penalty?: number | null;
  live_workers?: number | null;
  reason?: string;
}

export interface GrimmBusMessage {
  id: string | number;
  sender: string;
  recipient: string;
  kind: string;
  body?: string;
  created_at?: string;
}

export interface GrimmLogEntry {
  seq_start: number;
  kind: string;
  text?: string;
  item?: GrimmToolItem | null;
}

export interface GrimmWorktreeDiffFile {
  path: string;
  status?: string;
  binary?: boolean;
  additions?: number;
  deletions?: number;
  diff?: string;
  truncated?: boolean;
}

export interface GrimmReadFileResult {
  size?: number;
  mediaType?: string;
  encoding?: string;
  content?: string;
}

export interface GrimmModelOption {
  provider: string;
  model: string;
  label?: string;
  thinking?: string[];
  defaultThinking?: string;
}

export interface GrimmFileRef {
  path: string;
  hash: string;
}

export interface DevboxSpec {
  provider: string;
  productId: string;
  location: string;
  cpus: number;
  ramGiB: number;
  diskGB: number;
  hourlyUsd: number;
  monthlyUsd: number;
  bootEstMin: number;
}

export interface DevboxProposal {
  id: string;
  account_id?: number;
  session_id?: string | null;
  status: string;
  effective_status: string;
  provider: string;
  spec_json: DevboxSpec;
  hourly_usd: number;
  est_hours: number;
  est_total_usd: number;
  idle_timeout_min: number;
  hard_lifetime_min: number;
  spend_cap_usd: number;
  trigger_reason: string;
  queued_run_ids?: string[] | null;
  created_at: string;
  expires_at: string;
  decided_at?: string | null;
  decided_by?: string;
  devbox_id?: string | null;
  devbox_host_name?: string;
  devbox_state?: string;
  devbox_error?: string;
  repos?: { repo: string; directory?: string }[] | null;
}

export interface GrimmRunsAPI {
  renderCard: (it?: GrimmThreadItem | null) => HTMLDivElement;
  renderAskCard: (it?: GrimmThreadItem | null) => HTMLDivElement;
  renderAttachCard: (it?: GrimmThreadItem | null) => HTMLDivElement;
  renderSteerCard: (it?: GrimmThreadItem | null) => HTMLDivElement;
  renderDevboxCard?: (it?: GrimmThreadItem | null) => HTMLDivElement;
  updateDevboxProposals?: (items: DevboxProposal[]) => void;
  setMessageAttachments: (itemId: string, list: GrimmMessageAttachment[]) => void;
  /** Whether the item (proposal, run or itemKey) is a proposal still waiting for the human's decision. */
  isPendingProposal?: (key: string) => boolean;
  syncMessageActions: (msgNode: HTMLElement | null, text?: string, itemId?: string) => void;
  findMentionedPending: (text?: string) => GrimmWorkflowItem[];
  renderTray: () => void;
  /** Opens the Needs you tray (the tab on a phone). */
  openNeedsYou?: () => void;
  update: (items?: GrimmWorkflowItem[] | null) => void;
  renderPanel: (items?: (GrimmWorkflowItem | null | undefined)[] | null) => void;
  /** Opens and closes the workflow map over the session (workflow_dag.ts). */
  openMap: (opener?: HTMLElement | null) => void;
  closeMap: () => void;
}

/** Admission limits a host is measured against (workflow.Limits; GET /api/grimm/sessions/{id}/hosts). */
export interface GrimmHostLimits {
  cpu_pct: number;
  mem_pct: number;
  mem_peak_pct: number;
  load_per_cpu: number;
}

export type GrimmAdmissionState = "ok" | "near" | "full" | "unavailable";

/** One host the session uses, as the stream's `event: hosts` sends it (internal/web/grimm_hosts.go). */
export interface GrimmHostSummary {
  host: string;
  is_manager: boolean;
  online: boolean;
  available: boolean;
  availability: string;
  intermittent: boolean;
  has_reading: boolean;
  fresh: boolean;
  minute: string | null;
  cpus: number;
  cpu_avg_pct: number | null;
  cpu_max_pct: number | null;
  load1: number | null;
  load5: number | null;
  load15: number | null;
  load1_per_cpu: number | null;
  mem_total: number;
  mem_available_min: number;
  mem_used_pct: number | null;
  disk_used_pct: number | null;
  psi_cpu_some: number | null;
  psi_mem_some: number | null;
  psi_io_some: number | null;
  oom_kills_minute: number;
  running_agents: number;
  running_runs: number;
  waiting_runs: number;
  queued_runs: number;
  queue_head_reason: string;
  session_workers: number;
  session_running_runs: number;
  session_queued_runs: number;
  session_pending_proposals: number;
  admission_state: GrimmAdmissionState | string;
  admission_flags: string[] | null;
}

export interface GrimmHostsPayload {
  manager_host: string;
  limits: GrimmHostLimits;
  hosts: GrimmHostSummary[] | null;
}

export interface GrimmHostFilesystem {
  mount: string;
  device: string;
  fs_type: string;
  total: number;
  available: number;
  used_frac: number | null;
}

export interface GrimmHostOOM {
  at: string;
  pid: number;
  comm: string;
  agent_id: string;
  anon_rss: number;
}

export interface GrimmHostSessionAgent {
  name: string;
  role: string;
  agent_id: string;
  mem_max: number;
  cpu_seconds: number;
  processes_max: number;
  last_minute: string;
}

export interface GrimmHostQueuedRun {
  run_id: string;
  position: number;
  title: string;
  queue_reason: string;
  is_session_run: boolean;
}

/** GET /api/grimm/sessions/{id}/hosts/{host}: the summary plus what the sheet loads on open. */
export interface GrimmHostDetail extends GrimmHostSummary {
  limits: GrimmHostLimits;
  filesystems: GrimmHostFilesystem[] | null;
  recent_ooms: GrimmHostOOM[] | null;
  session_agents: GrimmHostSessionAgent[] | null;
  queued_list: GrimmHostQueuedRun[] | null;
}
