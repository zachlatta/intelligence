// Code generated from Go structs in internal/web/api_types.go (and internal/workflow).
// DO NOT EDIT. Regenerate with `make gen-web-types`.


export interface SQLRequest {
  query: string;
  limit?: number;
}

export interface SQLColumn {
  name: string;
  type: string;
}

export interface SQLResponse {
  columns: SQLColumn[];
  rows: unknown[][];
  rowCount: number;
  truncated: boolean;
}

export interface UploadAttachmentRequest {
  name: string;
  data: string;
}

export interface UploadAttachmentResponse {
  id: string;
  reference: string;
}

export interface MarkWhatsNewSeenRequest {
  ids: string[];
}

export interface BotChatOpeningReport {
  reportId?: string;
  opened: string;
  source: string;
  outcome: string;
  shownMs?: number | null;
  readyMs?: number | null;
  endedMs?: number | null;
}

export interface PageErrorReport {
  message: string;
  component: string;
  version: string;
}

export interface PageProbe {
  sentMs: number;
  serverAtMs?: number | null;
  backMs?: number | null;
}

export interface PageLoadReport {
  path: string;
  navigationType: string;
  ttfbMs: number;
  domContentLoadedMs: number;
  loadMs: number;
  durationMs: number;
  workerStartMs?: number | null;
  connectMs?: number | null;
  serverWaitMs?: number | null;
  responseId?: string;
  protocol?: string;
  firstByteAgoMs?: number | null;
  probes?: PageProbe[];
}

export interface ResolveLoginIncidentRequest {
  note: string;
}

export interface PushSubscriptionKeys {
  p256dh: string;
  auth: string;
}

export interface SavePushSubscriptionRequest {
  endpoint: string;
  keys: PushSubscriptionKeys;
}

export interface SavePushSubscriptionResponse {
  id: string;
}

export interface WorkflowLaunchSecretSubmission {
  name: string;
  value: string;
  multiline?: boolean;
}

export interface WorkflowSecretSubmission {
  id: string;
  value: string;
}

export interface DecideProposalRequest {
  reason?: string;
  secrets?: WorkflowLaunchSecretSubmission[];
  revision?: number;
  acceptNoLogins?: boolean;
}

export interface DecideProposalResponse {
  decision: string;
}

export interface ApproveProposalsBatchRequest {
  ids: string[];
  revisions?: Record<string, number>;
}

export interface ApproveProposalsBatchResult {
  id: string;
  status: string;
  message?: string;
}

export interface ApproveProposalsBatchResponse {
  results: ApproveProposalsBatchResult[];
}

export interface RejectProposalsBatchRequest {
  ids: string[];
  revisions?: Record<string, number>;
  reason?: string;
}

export interface RejectProposalsBatchResult {
  id: string;
  status: string;
  message?: string;
}

export interface RejectProposalsBatchResponse {
  results: RejectProposalsBatchResult[];
}

export interface ReplyToRunRequest {
  text: string;
  approve?: boolean;
  askEventId?: number;
  choice?: string;
  hold?: string;
}

export interface BulkReplyRequest {
  replies: BulkReplyItem[];
}

export interface BulkReplyItem {
  runId: string;
  text: string;
}

export interface BulkReplyResult {
  runId: string;
  status: string;
  message?: string;
}

export interface BulkReplyResponse {
  results: BulkReplyResult[];
}

export interface SubmitRunSecretsRequest {
  secrets: WorkflowSecretSubmission[];
  text?: string;
  approve?: boolean;
}

export interface RunStreamRun {
  status: string;
  statusLabel: string;
  step: number;
  stepTitle: string;
  currentActivity: string;
  terminal: boolean;
}

export interface RunStreamAgent {
  id: string;
  title: string;
  provider: string;
  model: string;
  status: string;
  parentId: string;
  depth: number;
  role: string;
  url: string;
}

export interface RunStreamAgents {
  agents: RunStreamAgent[];
  note: string;
}

export interface RunStreamEvent {
  id: number;
  kind: string;
  step?: number | null;
  toStep?: number | null;
  stepTitle: string;
  toStepTitle: string;
  at: string;
  html: string;
  transition: boolean;
}

export interface RunStreamBlock {
  seq: number;
  at?: string | null;
  kind: string;
  html: string;
}

export interface RunStreamBlocks {
  agentId: string;
  epoch: string;
  from: number;
  reset: boolean;
  truncated: boolean;
  url: string;
  blocks: RunStreamBlock[];
}

export interface BotQuietHours {
  start?: string;
  end?: string;
  tz?: string;
}

export interface BotSpec {
  slug: string;
  name: string;
  emoji: string;
  avatarShape?: string;
  avatarColor?: string;
  role: string;
  primary: boolean;
  template: string;
  provider: string;
  model: string;
  thinking: string;
  bgProvider: string;
  bgModel: string;
  bgThinking: string;
  modelGroup: string;
  bgModelGroup: string;
  preferModel: boolean;
  bgPreferModel: boolean;
  runtime: string;
  host: string;
  repo: string;
  repoUrl: string;
  notifyPolicy: string;
  ownerMain?: boolean | null;
  allowEmergencyNotices: boolean;
  maxGoals?: number;
  maxTurns?: number;
  turnLimitMinutes?: number;
  quietHours?: BotQuietHours | null;
  commsWakesEnabled?: boolean | null;
  reflectEnabled?: boolean | null;
  reflectEveryHours?: number | null;
  files: Record<string, string>;
}

export interface BotPatch {
  name?: string | null;
  emoji?: string | null;
  avatarShape?: string | null;
  avatarColor?: string | null;
  role?: string | null;
  primary?: boolean | null;
  status?: string | null;
  provider?: string | null;
  model?: string | null;
  thinking?: string | null;
  bgProvider?: string | null;
  bgModel?: string | null;
  bgThinking?: string | null;
  modelGroup?: string | null;
  bgModelGroup?: string | null;
  preferModel?: boolean | null;
  bgPreferModel?: boolean | null;
  runtime?: string | null;
  host?: string | null;
  repo?: string | null;
  repoUrl?: string | null;
  notifyPolicy?: string | null;
  maxGoals?: number | null;
  maxTurns?: number | null;
  turnLimitMinutes?: number | null;
  ownerMain?: boolean | null;
  allowEmergencyNotices?: boolean | null;
  quietHours?: BotQuietHours | null;
  commsWakesEnabled?: boolean | null;
  keepHost?: boolean | null;
  reflectEnabled?: boolean | null;
  reflectEveryHours?: number | null;
}

export interface Bot {
  id: string;
  slug: string;
  name: string;
  emoji: string;
  avatarShape: string;
  avatarColor: string;
  role: string;
  primary: boolean;
  template: string;
  status: string;
  provider: string;
  model: string;
  thinking: string;
  bgProvider: string;
  bgModel: string;
  bgThinking: string;
  modelGroupId: string;
  modelGroup: string;
  bgModelGroupId: string;
  bgModelGroup: string;
  preferModel: boolean;
  bgPreferModel: boolean;
  runtime: string;
  host: string;
  repo: string;
  repoUrl: string;
  notifyPolicy: string;
  maxGoals: number;
  maxTurns: number;
  turnLimitMinutes: number;
  ownerMain: boolean;
  allowEmergencyNotices: boolean;
  backgroundThreadId?: string;
  commsWakesEnabled: boolean;
  keepHost: boolean;
  reflectEnabled: boolean;
  reflectEveryHours: number;
  lastReflectedAt?: string;
  quietHours: unknown;
  createdBy: string;
  createdByAgentTokenId?: string | null;
  createdAt: string;
  updatedAt: string;
  defaultThreadId: string;
}

export interface BotThread {
  id: string;
  botId: string;
  title: string;
  default: boolean;
  createdAt: string;
}

export interface BotMessage {
  id: number;
  botId: string;
  threadId: string;
  role: string;
  originClass: string;
  author: string;
  body: string;
  turnId?: string;
  clientMessageId?: string;
  createdAt: string;
  answerNote?: string;
}

export interface BotFile {
  id: string;
  botId: string;
  path: string;
  content?: string;
  size: number;
  sha256: string;
  originClass: string;
  revision: number;
  updatedBy: string;
  updatedAt: string;
}

export interface BotRoutineSpec {
  name?: string | null;
  instructions?: string | null;
  cron?: string | null;
  every?: string | null;
  at?: string | null;
  tooLateAfter?: string | null;
  tz?: string | null;
  host?: string | null;
  gateCommand?: string | null;
  isolatedSession?: boolean | null;
  overlapPolicy?: string | null;
  modelClass?: string | null;
  maxConsecutiveFailures?: number | null;
  postsToMain?: boolean | null;
  status?: string | null;
}

export interface BotRoutine {
  id: string;
  botId: string;
  name: string;
  instructions: string;
  cron?: string;
  everySeconds?: number | null;
  runAt?: string;
  tz: string;
  gateCommand: string;
  isolatedSession: boolean;
  overlapPolicy: string;
  modelClass: string;
  maxConsecutiveFailures: number;
  consecutiveFailures: number;
  postsToMain: boolean;
  status: string;
  statusReason: string;
  nextAt?: string;
  createdBy: string;
  createdAt: string;
  tooLateAfter?: string;
  host?: string;
  hostOff?: string;
}

export interface BotThreadRequest {
  title: string;
}

export interface BotMessageRequest {
  text: string;
  threadId: string;
  clientMessageId?: string;
  goalId?: string;
  notAnswer?: boolean;
  postId?: string;
  noAnswer?: boolean;
  urgent?: boolean;
  timeZone?: string;
}

export interface BotUnarchiveRequest {
  slug?: string;
}

export interface BotUnarchived {
  bot: Bot;
  already: boolean;
  notes: string[];
}

export interface BotFileRequest {
  path: string;
  content: string;
  expectSha256: string;
}

export interface BotOwnerRules {
  content: string;
  sha256: string;
  revision: number;
  updatedBy: string;
  updatedAt: string;
}

export interface BotOwnerRulesRequest {
  content: string;
  expectSha256?: string;
}

export interface BotAlertKey {
  id: string;
  botId: string;
  deviceName: string;
  prefix: string;
  key?: string;
  createdAt: string;
  expiresAt: string;
  lastUsedAt?: string | null;
  revokedAt?: string | null;
}

export interface CreateBotAlertKeyRequest {
  deviceName: string;
  ttlDays?: number;
  expiresAt?: string;
}

export interface RevokeBotAlertKeyResponse {
  id: string;
  revoked: boolean;
}

export interface BotOwnerProfileRevertRequest {
  revision: number;
  andLater?: boolean;
}

export interface BotRunResponse {
  turnId: string;
}

export interface BotReflectResponse {
  turnId: string;
  queued: boolean;
}

export interface BotGateTestRequest {
  gateCommand: string;
}

export interface BotGateTest {
  ok: boolean;
  validJson: boolean;
  wakeAgent: boolean;
  exitCode: number;
  summary: string;
  data: unknown;
  stdout: string;
  stderr: string;
  error: string;
  durationMs: number;
  host: string;
  commandId: string;
}

export interface BotReadResponse {
  lastReadMessageId: number;
}

export interface BotRosterRow {
  id: string;
  slug: string;
  name: string;
  avatar: string;
  tone: number;
  avatarShape: string;
  avatarColor: string;
  role: string;
  status: string;
  archived: boolean;
  primary: boolean;
  label: string;
  unread: number;
  preview: string;
  lastMessageRole: string;
  lastMessageAt?: string | null;
  fromOwner: boolean;
  sender: string;
  goalTitle: string;
  goalStatus: string;
  runningGoals: string[];
  openGoals: number;
  waiting?: BotWaitingGoal | null;
  waitingGoals: number;
  model: string;
  modelIsGroup: boolean;
  host: string;
  defaultThreadId: string;
}

export interface BotWaitingGoal {
  id: string;
  threadId: string;
  title: string;
  question: string;
}

export interface BotStreamBeat {
  at: number;
}

export interface BotRoster {
  bots: BotRosterRow[];
}

export interface CommsChannel {
  id: string;
  slug: string;
  name: string;
  description: string;
  openTopics: number;
  waitingTopics: number;
  lastMessageAt?: string | null;
}

export interface CommsTopic {
  id: string;
  channel: string;
  title: string;
  status: string;
  ownerBot: string;
  decision: string;
  botTurnsUsed: number;
  maxBotTurns: number;
  createdAt: string;
  lastMessageAt: string;
  waitingSince?: string | null;
  messages: number;
  lastMessageId: number;
  lastSender: string;
  preview: string;
  bots: string[];
  unread: number;
  queued: string[];
  working: string[];
  asking: number[];
}

export interface CommsRef {
  kind: string;
  id?: string;
  bot?: string;
  path?: string;
}

export interface CommsReaction {
  emoji: string;
  by: string[];
}

export interface CommsWake {
  bot: string;
  status: string;
  reason?: string;
  turnId?: string;
}

export interface CommsMessage {
  id: number;
  sender: string;
  bot: string;
  turnId: string;
  body: string;
  html: string;
  mentions: string[];
  silent: string[];
  refs: CommsCheckedRef[];
  reactions: CommsReaction[];
  cards: BotStreamCard[];
  createdAt: string;
  proposed?: CommsMessageProposal | null;
}

export interface CommsCheckedRef {
  kind: string;
  id: string;
  bot: string;
  path: string;
  verified: boolean;
  title: string;
  body: string;
  link: string;
  approved?: boolean;
}

export interface CommsMessageProposal {
  id: string;
  by: string;
  claimed: boolean;
  approvedBy: string;
}

export interface CommsOverview {
  paused: boolean;
  enabled: string[];
  channels: CommsChannel[];
  topics: CommsTopic[];
}

export interface CommsThread {
  topic: CommsTopic;
  messages: CommsMessage[];
  earlier: number;
  questions: CommsMessage[];
}

export interface CommsPostRequest {
  channel?: string;
  topic?: string;
  text: string;
  refs?: CommsRef[];
  owner?: string;
}

export interface CommsPosted {
  topic: CommsTopic;
  messageId: number;
  wakes: CommsWake[];
  notice: string;
  unknown: string[];
}

export interface NeedsYouBotChange {
  key: string;
  label: string;
  effect: string;
  old: string;
  new: string;
  ownerOnly: boolean;
}

export interface NeedsYouBotMember {
  proposalId: string;
  revision: number;
  botId: string;
  botSlug: string;
  botName: string;
  avatar: string;
  tone: number;
  summary: string;
  reason: string;
  createdAt: string;
  adviceBotName: string;
  adviceVerdict: string;
  adviceReason: string;
  adviceAboutSelf: boolean;
  fromPrimaryBot: boolean;
}

export interface NeedsYouBotUpdate {
  ownerOnly: boolean;
  changes: NeedsYouBotChange[];
  members: NeedsYouBotMember[];
}

export interface ShownCard {
  kind: string;
  id: string;
  revision: number;
}

export interface NeedsShownRequest {
  cards: ShownCard[];
}

export interface NeedsYouRow {
  exposureRevision?: number;
  passReason?: string;
  card?: BotStreamCard | undefined;
  kind: string;
  id: string;
  botId: string;
  threadId: string;
  asker: string;
  askerKind: string;
  askerVerified: boolean;
  askerRunId: string;
  askerHost: string;
  askerClaimed: string;
  reason: string;
  operation: string;
  groupKey: string;
  groupCount: number;
  botUpdate?: NeedsYouBotUpdate | null;
  text: string;
  action: string;
  revision: number;
  askedAt: string;
  older: boolean;
  adviceBotName: string;
  adviceVerdict: string;
  adviceReason: string;
  adviceAboutSelf: boolean;
  fromPrimaryBot: boolean;
  waiting: number;
  link: string;
  postId: string;
  postBotName: string;
  postText: string;
  postRequestId: string;
}

export interface BotGroupResult {
  members: string[];
  cards: BotStreamCard[];
}

export interface NeedsYou {
  groupResults?: BotGroupResult[];
  items: NeedsYouRow[];
  total: number;
  recent: number;
}

export interface BotsNextPreset {
  key: string;
  label: string;
  template: string;
  emoji: string;
  role: string;
}

export interface BotsNextBoot {
  version: string;
  account?: string;
  roster: BotRoster;
  needs: NeedsYou;
  presets: BotsNextPreset[];
  dictation: string;
  pingMs: number;
  outliner?: string;
  pdwReview?: string;
}

export interface BotStreamState {
  botId: string;
  slug: string;
  threadId: string;
  status: string;
  label: string;
  queuedTurns: number;
  activeTurnId: string;
  activeTurnStatus: string;
  host: string;
  agentId: string;
  agentStatus: string;
  agentUrl: string;
  activeGoal?: BotStreamGoal | null;
  goals?: BotStreamGoal[];
  openGoals: number;
  workingThreads: string[];
  notNow?: string;
  heardTo?: number;
  ownerMain?: boolean;
  background?: BotStreamBackground | null;
  posts?: BotStreamPost[];
}

export interface BotStreamPost {
  id: string;
  messageId: number;
  reason: string;
  status: string;
  title: string;
  about: BotStreamRef[];
  topic?: string;
  asked?: BotStreamRef | null;
  answerId?: number;
  request?: BotStreamPostRequest | null;
}

export interface BotStreamRef {
  id: number;
  threadId: string;
  text: string;
}

export interface BotStreamPostRequest {
  kind: string;
  id: string;
  outcome?: string;
}

export interface BotStreamBackground {
  threadId: string;
  working: number;
  queued: number;
  doing: string;
}

export interface BotStreamGoal {
  id: string;
  threadId: string;
  title: string;
  status: string;
  roundCount: number;
  maxRounds: number;
  elapsedMs: number;
  tokensUsed: number;
  lastProgress: string;
  blockedReason: string;
  question: string;
  posted?: boolean;
}

export interface BotGoal {
  id: string;
  botId: string;
  threadId: string;
  title: string;
  objective: string;
  criteria: string;
  status: string;
  createdBy: string;
  createdByBotId?: string | null;
  sourceTurnId?: string | null;
  sourceRoutineId?: string | null;
  roundCount: number;
  maxRounds: number;
  stallCount: number;
  stallLimit: number;
  auditDone: boolean;
  tokensUsed: number;
  elapsedMs: number;
  lastProgress: string;
  blockedReason: string;
  pauseReason: string;
  auditSummary: string;
  nextRoundAfter?: string | null;
  createdAt: string;
  updatedAt: string;
  completedAt?: string | null;
}

export interface BotStreamCard {
  id: string;
  server: string;
  resourceUri: string;
  toolName?: string;
  appUrl: string;
  _meta?: Record<string, Record<string, string>> | undefined;
  structuredContent?: Record<string, unknown> | undefined;
}

export interface BotStreamMessage {
  id: number;
  threadId: string;
  role: string;
  originClass: string;
  author: string;
  fromOwner: boolean;
  sender: string;
  body: string;
  html: string;
  turnId: string;
  ack?: boolean;
  backupModel?: string;
  backupFor?: string;
  clientMessageId?: string;
  betweenBots?: boolean;
  about?: string;
  post?: BotStreamPost | null;
  goalId?: string;
  copyOf?: BotStreamRef | null;
  waitedUntil?: string | null;
  cards?: BotStreamCard[];
  choices?: string[];
  createdAt: string;
  rev?: string;
}

export interface BotStreamMessageCards {
  messageId: number;
  cards: BotStreamCard[];
}

export interface BotStreamHistory {
  firstId: number;
  lastId: number;
  unreadId: number;
  latestId?: number;
}

export interface BotStreamKept {
  ids: number[];
}

export interface BotStreamTurn {
  id: string;
  kind: string;
  status: string;
  outcome: string;
  error: string;
  failure: string;
  canRetry: boolean;
  messageIds: number[];
  summary: string;
  routineName: string;
  host: string;
  agentId: string;
  agentUrl: string;
  createdAt: string;
  startedAt?: string | null;
  finishedAt?: string | null;
  work?: BotStreamWork | null;
}

export interface BotStreamTurns {
  turns: BotStreamTurn[];
}

export interface BotStreamStart {
  turnId: string;
  kind: string;
  routineName: string;
  retrying: boolean;
  retryAt?: string | null;
  reason: string;
  detail: string;
  uncertain: boolean;
  canRetry: boolean;
  createdAt: string;
}

export interface BotStreamStarts {
  starts: BotStreamStart[];
}

export interface BotStreamActivity {
  turnId: string;
  agentId: string;
  text: string;
  html: string;
  doing: string;
  steps: BotStreamStep[];
  earlier?: boolean;
}

export interface BotStreamRemoved {
  id: number;
  clientMessageId?: string;
}

export interface BotStreamStop {
  turnId: string;
  messageId: number;
  began: boolean;
  at: string;
}

export interface BotStreamStops {
  stops: BotStreamStop[];
}

export interface BotWaitingEditRequest {
  text: string;
  expectText: string;
}

export interface BotWaitingRefusal {
  message: string;
  reason: string;
  current?: BotStreamMessage | null;
}

export interface BotStreamStep {
  seq: number;
  end?: number;
  n?: number;
  text: string;
  said?: boolean;
  thinking?: boolean;
  status?: string;
}

export interface BotStreamWork {
  files?: number;
  commands?: number;
  reads?: number;
  searches?: number;
  pages?: number;
  other?: number;
  thoughts?: number;
}

export interface BotStreamDid {
  turnId: string;
  steps: BotStreamStep[];
  earlier?: boolean;
}

export interface DevboxRepoSpec {
  repo: string;
  directory?: string;
}

export interface DevboxReadinessCheck {
  name: string;
  ok: boolean;
  detail?: string;
  error?: string;
}

export interface DevboxReadinessReport {
  ok: boolean;
  checkedAt: string;
  checks: DevboxReadinessCheck[];
  summary?: string;
}

export interface ProposeDevboxRequest {
  repos?: DevboxRepoSpec[];
  quote?: DevboxQuoteOverrides | null;
  reason?: string;
}

export interface ProposeDevboxResponse {
  proposalId: string;
  provider: string;
  cpus: number;
  ramGiB: number;
  hourlyUsd: number;
  estTotalUsd: number;
  idleTimeoutMin: number;
  hardLifetimeMin: number;
  spendCapUsd: number;
  triggerReason: string;
  repos?: DevboxRepoSpec[];
  expiresAt: string;
  limits: DevboxQuoteRequest;
  matches: DevboxSpec[];
  closest: DevboxSpec[];
  note?: string;
}

export interface DevboxQuoteOverrides {
  minRamGiB?: number | null;
  minCpus?: number | null;
  maxHourlyUsd?: number | null;
  locations?: string[];
  preferFast?: boolean | null;
}

export interface DevboxQuoteRequest {
  minRamGiB: number;
  minCpus: number;
  maxHourlyUsd: number;
  locations: string[];
  preferFast: boolean;
}

export interface DevboxProposeDefaults {
  defaults: DevboxQuoteRequest;
  saved: boolean;
  saved_fields: DevboxQuoteOverrides;
  max_hourly_limit_usd: number;
  locations: string[];
  hard_lifetime_min: number;
}

export interface SaveDevboxSpendLimitRequest {
  usd: number | null;
  confirm?: boolean;
}

export interface DevboxSpendLimits {
  monthlyUsd: number;
  boxUsd: number;
  savedMonthlyUsd?: number | null;
  savedBoxUsd?: number | null;
  serverMonthlyUsd: number;
  serverBoxUsd: number;
  maxActive: number;
  savedMaxActive?: number | null;
  serverMaxActive: number;
  autoApprove: boolean;
}

export interface DevboxLargeRaise {
  error: string;
  confirmNeeded: boolean;
  fromUsd: number;
  toUsd: number;
}

export interface RemoveFromQueueRequest {
  why?: string;
  undo?: boolean;
}

export interface StopQueueRequest {
  repo: string;
  why?: string;
}

export interface SwitchMergingRequest {
  on?: boolean;
  why?: string;
}

export interface RemoveMergeRequest {
  why?: string;
}

export interface QueueSettingsChange {
  repo: string;
  mode?: string | null;
  stopBotSlugs?: string[] | null;
  reorderBotSlugs?: string[] | null;
  botIds?: Record<string, string>;
  unwalledHostAllowlist?: Record<string, string[]> | null;
  password?: string;
  landBinding?: string;
  resolveLease?: string;
  observedTip?: string;
  sendersDrained?: boolean;
  resolution?: string;
}

export interface GateReviewsSetting {
  enforced?: boolean;
}

export interface SaveDevboxMaxActiveRequest {
  count: number | null;
  confirm?: boolean;
}

export interface DevboxLargeActiveRaise {
  error: string;
  confirmNeeded: boolean;
  from: number;
  to: number;
}

export interface ApproveDevboxProposalRequest {
  idleTimeoutMin?: number | null;
  hardLifetimeMin?: number | null;
  spendCapUsd?: number | null;
  repos?: DevboxRepoSpec[];
}

export interface ApproveDevboxProposalResponse {
  proposalId: string;
  devboxId: string;
  hostName: string;
  provider: string;
  providerInstanceId: string;
  state: string;
  hourlyUsd: number;
  idleTimeoutMin: number;
  hardLifetimeMin: number;
  spendCapUsd: number;
}

export interface AllowDevboxWorkRequest {
  workflowId: string;
  repository: string;
}

export interface AddDevboxRepoRequest {
  repo: string;
  directory?: string;
}

export interface AddDevboxRepoResponse {
  devboxId: string;
  hostName: string;
  repo: string;
  directory?: string;
  repos: DevboxRepoSpec[];
  commandId?: string;
}

export interface VerifyDevboxResponse {
  devboxId: string;
  hostName: string;
  state: string;
}

export interface EndDevboxResponse {
  devboxId: string;
  hostName: string;
  state: string;
}

export interface DevboxesPayload {
  configured: boolean;
  month_spent_usd: number;
  month_budget_usd: number;
  proposals: DevboxProposalView[];
  boxes: DevboxView[];
  propose_defaults?: DevboxProposeDefaults | null;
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
  limits?: DevboxQuoteRequest | null;
}

export interface DevboxProposalView {
  id: string;
  provider: string;
  spec_json: DevboxSpec;
  hourly_usd: number;
  est_hours: number;
  est_total_usd: number;
  idle_timeout_min: number;
  hard_lifetime_min: number;
  spend_cap_usd: number;
  trigger_reason: string;
  repos: DevboxRepoSpec[];
  created_at: string;
  expires_at: string;
}

export interface DevboxView {
  id: string;
  host_name: string;
  provider: string;
  hourly_usd: number;
  state: string;
  step: string;
  step_at?: string | null;
  created_at: string;
  ready_at?: string | null;
  last_active_at?: string | null;
  idle_since?: string | null;
  idle_timeout_min: number;
  hard_expires_at: string;
  end_requested_at?: string | null;
  order_again_until?: string | null;
  spend_cap_usd: number;
  accrued_usd: number;
  hard_cap_warned_at?: string | null;
  wiping_started_at?: string | null;
  wipe_method: string;
  wipe_verified_at?: string | null;
  deleted_at?: string | null;
  delete_reason: string;
  last_error: string;
  active: boolean;
  online: boolean;
  availability: string;
  host_draining: boolean;
  agents: number;
  running_agents: number;
  minute?: string | null;
  cpus: number;
  cpu_avg_pct?: number | null;
  load1?: number | null;
  mem_total: number;
  mem_used_pct?: number | null;
  active_runs: number;
  burst_moves: number;
  repos: DevboxRepoSpec[];
  reported_repos: string[];
  ssh_host_key: string;
  ssh_fingerprint: string;
  readiness_json?: DevboxReadinessReport | null;
  readiness_checked_at?: string | null;
  events: DevboxEventView[];
  runs: DevboxRunView[];
  burst_runs: DevboxRunView[];
}

export interface DevboxEventView {
  at: string;
  state: string;
  step: string;
  detail: string;
  error: string;
}

export interface DevboxRunView {
  id: string;
  title: string;
  status: string;
  from_host?: string;
}

export interface BotSSEEventMap {
  bot: BotStreamState;
  turns: BotStreamTurns;
  starts: BotStreamStarts;
  history: BotStreamHistory;
  kept: BotStreamKept;
  message: BotStreamMessage;
  edited: BotStreamMessage;
  removed: BotStreamRemoved;
  stops: BotStreamStops;
  cards: BotStreamMessageCards;
  activity: BotStreamActivity;
  work: BotStreamDid;
  ready: BotStreamState;
}

export type BotSSEEvent =
  | { type: "bot"; data: BotStreamState; lastEventId: string }
  | { type: "turns"; data: BotStreamTurns; lastEventId: string }
  | { type: "starts"; data: BotStreamStarts; lastEventId: string }
  | { type: "history"; data: BotStreamHistory; lastEventId: string }
  | { type: "kept"; data: BotStreamKept; lastEventId: string }
  | { type: "message"; data: BotStreamMessage; lastEventId: string }
  | { type: "edited"; data: BotStreamMessage; lastEventId: string }
  | { type: "removed"; data: BotStreamRemoved; lastEventId: string }
  | { type: "stops"; data: BotStreamStops; lastEventId: string }
  | { type: "cards"; data: BotStreamMessageCards; lastEventId: string }
  | { type: "activity"; data: BotStreamActivity; lastEventId: string }
  | { type: "work"; data: BotStreamDid; lastEventId: string }
  | { type: "ready"; data: BotStreamState; lastEventId: string };

export interface BotRosterSSEEventMap {
  roster: BotRoster;
  needs: NeedsYou;
  ready: BotStreamBeat;
  ping: BotStreamBeat;
}

export type BotRosterSSEEvent =
  | { type: "roster"; data: BotRoster; lastEventId: string }
  | { type: "needs"; data: NeedsYou; lastEventId: string }
  | { type: "ready"; data: BotStreamBeat; lastEventId: string }
  | { type: "ping"; data: BotStreamBeat; lastEventId: string };

export interface CommsSSEEventMap {
  overview: CommsOverview;
  topic: CommsThread;
  ready: BotStreamBeat;
  ping: BotStreamBeat;
}

export type CommsSSEEvent =
  | { type: "overview"; data: CommsOverview; lastEventId: string }
  | { type: "topic"; data: CommsThread; lastEventId: string }
  | { type: "ready"; data: BotStreamBeat; lastEventId: string }
  | { type: "ping"; data: BotStreamBeat; lastEventId: string };

export interface RunSSEEventMap {
  run: RunStreamRun;
  agents: RunStreamAgents;
  run_event: RunStreamEvent;
  blocks: RunStreamBlocks;
  ready: RunStreamRun;
  done: RunStreamRun;
}

export type RunSSEEvent =
  | { type: "run"; data: RunStreamRun; lastEventId: string }
  | { type: "agents"; data: RunStreamAgents; lastEventId: string }
  | { type: "run_event"; data: RunStreamEvent; lastEventId: string }
  | { type: "blocks"; data: RunStreamBlocks; lastEventId: string }
  | { type: "ready"; data: RunStreamRun; lastEventId: string }
  | { type: "done"; data: RunStreamRun; lastEventId: string };

export interface DevboxesSSEEventMap {
  devboxes: DevboxesPayload;
}

export type DevboxesSSEEvent =
  | { type: "devboxes"; data: DevboxesPayload; lastEventId: string };
