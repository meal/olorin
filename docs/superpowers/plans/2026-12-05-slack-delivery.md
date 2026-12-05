# Slack Delivery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A separate process, `olorin slack`, posts one Slack message per investigated incident and keeps it current until the incident closes, without ever posting twice or affecting the operator.

**Architecture:** A new package `internal/slack` holds a renderer (brief → Block Kit message), a small client over `slack-go/slack` that classifies errors, and a delivery reconciler that watches Incidents and records what it sent in `status.delivery`. A strict fake of Slack's two methods lives in `internal/slack/fake` and is served by the demo image. The chart gains an optional second Deployment with its own ServiceAccount, Role and Secret.

**Tech Stack:** Go 1.27.4, controller-runtime v0.25.3, envtest (Kubernetes 1.37.0), Helm v4.3.2, kind v0.33.0. One new Go module: `github.com/slack-go/slack` at its latest release when Task 3 starts (v0.36.0 on 2026-12-05; check with `go list -m -versions`).

**Spec:** `docs/superpowers/specs/2026-12-05-slack-delivery-design.md`

## Global Constraints

- Without a `slack` block and with `slack.enabled: false` nothing changes: `make replay` output, every existing golden and the operator's rendered manifests are byte-identical, except the CRD, which gains `status.delivery`.
- The operator never opens the Slack token file and never calls Slack. The Slack process never reads target namespaces, the tokens Secret, Prometheus or the model.
- A Slack failure never delays or changes an investigation or an assessment.
- One message per incident. Order is post, then store `ts`. Nothing posts when the Incident, read from the API server, already has a `ts`, when this process already posted for its UID, or when the CRD does not store `status.delivery`.
- A closed message (`status.delivery.closed`) is never edited or replied to again.
- Stored `status.delivery.channel` and `ts` never steer the bot: `ts` must match `^[0-9]{10}\.[0-9]{6}$` and `channel` must equal the configured channel, else no call is made for that incident; a `ts` held by two Incidents is edited for neither.
- Every text object sent is `plain_text`. Text from outside (alert name, service, environment, playbook hypothesis, model sentences) passes through `kube.Printable` and has `<`→`‹`, `>`→`›`. The fallback `text` also has `&`→`&amp;`. `unfurl_links` and `unfurl_media` are false. No `reply_broadcast`.
- Limits, verbatim: header text 150 characters; section text cut at 2,900 with the suffix `… (cut; see olorin brief)`; at most 45 blocks; post only when the investigation completed less than `1h` ago; each Slack call times out after `10s`; transient failures back off from `5s` to `5m`; `auth`, `channel` and `rejected` failures retry every `5m`; calls to one channel are at least `1s` apart; old-CRD probe repeats every `5m`.
- Delivery states: `Delivered`, `Failed`. Error classes: `unreachable`, `timeout`, `rate_limited`, `auth`, `channel`, `rejected`. Slack's error text is logged (through `kube.Printable`, cut to 200 characters), never stored.
- Configuration: `slack.channel` matches `^[CG][A-Z0-9]{8,}$`; `slack.tokenFile` is required and lies under `/etc/olorin/slack/`; `slack.apiURL` defaults to `https://slack.com/api` and is checked with `config.CheckURL`.
- The message never contains the timeline, the evidence table, source references, raw labels, addresses or tokens.
- Tests use real things: envtest for the controller, the strict fake over `httptest` for Slack. The fake rejects what Slack's documentation says Slack rejects. An input a compliant server cannot produce is constructed in the test and named as constructed. No sleep-then-assert.
- Safety: every script and test sets its own `KUBECONFIG` before any kubectl, helm or kind call; Go tests are run with `KUBECONFIG=/nonexistent-kubeconfig`; `~/.kube/config` is never read. Only kind clusters `olorin-e2e` and `olorin-demo` may be created or deleted. No real Slack token, workspace, channel ID or host name in any tracked file; examples use `C0123456789`.
- The repository is public: comments and docs describe the code, not how it was produced.

## Review Focus

1. An alert whose name is `<!channel> <@U123> <http://x|y> *b*` and a model sentence holding the same: every block shows `‹…›`, no `mrkdwn` object exists, and the fake (which rejects `<` in any text) accepts the message (Task 2 `TestRenderHostileText`, Task 4 `TestDeliverHostileAlert`).
2. A restart or a new leader with messages already posted: no new post; and with an old CRD: no post at all until the CRD stores the field (Task 4 `TestDeliverRestart`, `TestDeliverOldCRD`).
3. Forty incidents firing at once while Slack answers 429 to every third call: each ends `Delivered` with a distinct `ts`, the fake holds exactly forty messages, and no two posts were less than a second apart on the test clock (Task 4 `TestDeliverStorm`).
4. The largest investigation the CRD allows (32 evidence records with 10-row tables, 512-character hypothesis, three 300-character model sentences, 63-byte labels): the message passes the fake's limits (Task 2 `TestRenderLargest`).
5. `status.delivery` edited by hand to another channel, a malformed `ts`, or another Incident's `ts`: no Slack call (Task 4 `TestDeliverTamperedRecord`).

---

### Task 1: Configuration block and status field

**Files:**
- Modify: `internal/config/config.go`, `internal/config/config_test.go`, `api/v1alpha1/incident_types.go` (+ `make generate`; the CRD in `charts/olorin/crds/` and deepcopy are committed), the API tests beside it.

**Interfaces:**
- Produces:
  - `config.Slack{Channel, TokenFile, APIURL string}`; `config.Config` gains `Slack *Slack`; `config.DefaultSlackAPIURL = "https://slack.com/api"`; `config.SlackTokenDir = "/etc/olorin/slack/"`.
  - `v1alpha1.Delivery{Channel string; TS string; Hash string; DeliveredAt *metav1.Time; Closed bool; State DeliveryState; ErrorClass string; Attempts int32}` with JSON names `channel, ts, hash, deliveredAt, closed, state, errorClass, attempts` (all `omitempty`); `v1alpha1.DeliveryDelivered = "Delivered"`, `DeliveryFailed = "Failed"`; `IncidentStatus` gains `Delivery *Delivery` (`json:"delivery,omitempty"`).
  - CRD validation: `state` enum; `errorClass` enum of the six classes or empty; `ts` max length 32; `channel` max length 32; `hash` max length 80; `attempts` minimum 0.

- [ ] **Step 1: Config tests.** Table test `TestSlackBlock`: a full block loads with the given values; an absent `apiURL` becomes the default; absent block → `Slack == nil`. Rejected, each with an error naming the field: channel `general`, `#general`, `C123`, empty; `tokenFile` empty, `/etc/olorin/tokens/slack`, `/etc/olorin/slack/../tokens/x`; `apiURL` `ftp://x`, `https://u:p@x`, `https://x/api?a=b`.
- [ ] **Step 2: Run (`go test ./internal/config/`), see them fail, implement, run green.**
- [ ] **Step 3: API tests** (envtest, beside the existing CRD tests): an Incident status with a full `delivery` round-trips; `state: Sent`, `errorClass: other`, a 33-character `ts` and `attempts: -1` are rejected by the API server.
- [ ] **Step 4: Add the types, run `make generate`, run `make test-envtest` green.**
- [ ] **Step 5: Commit** (`Add the slack configuration block and status.delivery`).

### Task 2: The message renderer

**Files:**
- Create: `internal/slack/render.go`, `internal/slack/render_test.go`, `internal/slack/testdata/messages/*.json` (goldens).
- Modify: `go.mod`, `go.sum` (adds `github.com/slack-go/slack`, imported as `slackapi`).

**Interfaces:**
- Consumes: `brief.Brief`, `brief.Validate`, `investigate.Brief(inc, k)`, `kube.Printable`.
- Produces:
  - `slack.Message{Text string; Blocks []slackapi.Block}`.
  - `func Render(inc *v1alpha1.Incident, b brief.Brief) Message` — never fails; `b` is already validated.
  - `func Unbuilt(inc *v1alpha1.Incident) Message` — headline plus `The brief could not be built; run olorin brief <name> for the reason.`
  - `func (m Message) Hash() string` — `"sha256:" + hex` of the JSON of `{text, blocks}`.
  - `func Clean(s string) string` — `kube.Printable`, then `<`→`‹`, `>`→`›`.
  - `func ClosingReply(inc *v1alpha1.Incident) string` — `Resolved at 15:04 UTC.` (the Resolved condition's time) or `Superseded by a newer episode.`
  - Constants `MaxHeader = 150`, `MaxSection = 2900`, `MaxBlocks = 45`, `CutSuffix = "… (cut; see olorin brief)"`.

Blocks, in order (spec "The message"): header; impact; facts; playbook hypothesis if any; model assessment (same label and "not available"/"withheld" lines as the text brief) if `b.Assessment != nil`; missing evidence if any; next step; a context block with procedure name and version, the incident name and `olorin brief <name>`. Sections are `plain_text` section blocks; the notice of a changed procedure (`b.Notice`), when set, is the first section. Header prefix by phase: `🔴 Firing`, `✅ Resolved`, `⚪ Superseded`.

- [ ] **Step 1: Golden tests.** `TestRenderGoldens` builds briefs through `investigate.Brief` from the stored-investigation fixtures the brief tests already use (scenario A action, scenario B with advice, no procedure, Prometheus down, advice failed) plus one Resolved and one Superseded incident, and compares the message JSON with `testdata/messages/<name>.json` (`-update` flag as the existing goldens use). Each golden is read by a person before it is committed.
- [ ] **Step 2: Property tests.**
  - `TestRenderHostileText`: the string `<!channel> <@U123> <http://x|y> *b* &` as alert name, service, environment, playbook hypothesis and model sentence → no block text contains `<` or `>`; every text object's type is `plain_text`; `Text` contains `&amp;` and no `<`.
  - `TestRenderLargest`: the largest investigation (Review Focus 4, built in the test) → at most 45 blocks, header ≤ 150 characters, every section ≤ 3000 characters, a cut section ends with `CutSuffix`.
  - `TestRenderLeavesOut`: a brief with timeline events and evidence source references → none of the event texts, `prometheus:` or `kubernetes:` references appear anywhere in the JSON.
  - `TestHash`: equal messages hash equal; a changed phase, fact or assessment changes the hash.
  - `TestUnbuilt`, `TestClosingReply`.
- [ ] **Step 3: Run, see them fail, implement, run green.**
- [ ] **Step 4: Commit** (`Render a brief as a Slack message`).

### Task 3: Slack client and the strict fake

**Files:**
- Create: `internal/slack/client.go`, `internal/slack/client_test.go`, `internal/slack/fake/fake.go`, `internal/slack/fake/fake_test.go`.
- Modify: `cmd/demo/main.go` (+ test), `internal/demo/roles.go` if roles are listed there.

**Interfaces:**
- Produces:
  - `slack.Client{APIURL, TokenFile string; HTTP *http.Client}`; the token file is read on every call; redirects are not followed.
  - `func (c *Client) Post(ctx, channel string, m Message) (ts string, err error)`; `Update(ctx, channel, ts string, m Message) error`; `Reply(ctx, channel, ts, text string) error` (`thread_ts`, `plain_text`, no broadcast).
  - `slack.Error{Class string; Detail string; RetryAfter time.Duration}`; classes are the six of the Global Constraints. Mapping: no connection / 5xx → `unreachable`; deadline → `timeout`; HTTP 429 → `rate_limited` with `RetryAfter`; `invalid_auth`, `not_authed`, `token_revoked`, `token_expired`, `account_inactive`, `missing_scope`, an unreadable or empty token file → `auth`; `channel_not_found`, `not_in_channel`, `is_archived` → `channel`; everything else with `ok: false`, including `message_not_found` and `cant_update_message` → `rejected`. `func Gone(err error) bool` is true for the last two.
  - `fake.Server` (`http.Handler`): `fake.New(token, channel string) *Server`; `Messages() []fake.Message` (`TS, Text string; Blocks json.RawMessage; Edits int; Replies []string`); `FailNext(n int, kind string)` with kinds `429`, `500`, `hang`, or a Slack error name; `Calls() int`. It serves `POST /chat.postMessage`, `POST /chat.update`, `GET /messages` (JSON of `Messages()`), `POST /fail?n=&kind=`.
  - Demo role `demo slack-fake --listen ADDR --token T --channel C`.
- The fake rejects, with Slack's error names: a missing or wrong bearer token (`invalid_auth`); another channel (`channel_not_found`); more than 50 blocks, a section text over 3000, a header over 150, any text object that is not `plain_text` (`invalid_blocks`); any `<` in a text object or in `text` (`invalid_blocks`; Slack itself accepts this — the fake is stricter on purpose, so that an unescaped mention or link fails a test); `chat.update` or `thread_ts` naming a `ts` it does not hold (`message_not_found`); a post without `text` and `blocks` (`no_text`). It issues `ts` values in Slack's format, strictly increasing.

- [ ] **Step 1: Fake tests** (`fake_test.go`): one case per rejection above; post → update → reply round-trip; `FailNext` kinds; `GET /messages`.
- [ ] **Step 2: Implement the fake, run green.**
- [ ] **Step 3: Client tests** against the fake over `httptest`: `TestClientPostUpdateReply`; `TestClientErrorClasses` (one row per mapping above; `hang` with a 10 s client timeout shortened through the context → `timeout`; 429 with `Retry-After: 7` → `RetryAfter == 7s`); `TestClientRereadsToken` (the file changes between calls); `TestClientSendsNoUnfurl` (the request the fake received has both unfurl flags false); `TestClientLogsNoToken` (the error's `Detail` never contains the token).
- [ ] **Step 4: Implement the client over `slackapi` (`OptionAPIURL`, `OptionHTTPClient`), run green.** If the library cannot express something above, say so in the report rather than working around it silently.
- [ ] **Step 5: Demo role and its test; commit** (`Add the Slack client and a strict fake of its API`).

### Task 4: The delivery reconciler

**Files:**
- Create: `internal/slack/deliver.go`, `internal/slack/deliver_test.go`, `internal/slack/metrics.go`, `internal/slack/main_test.go` (envtest start, as `internal/investigate/main_test.go`).

**Interfaces:**
- Consumes: Tasks 1–3; `investigate.Brief`, `investigate.Knowledge`; `internal/testenv`.
- Produces:
  - `slack.Reconciler{Client client.Client; APIReader client.Reader; Config *config.Config; Knowledge *investigate.Knowledge; Slack *Client; Now func() time.Time; Metrics *Metrics; Wait func(ctx context.Context, d time.Duration) error}` (`Wait` nil → a real timer; tests pass a fake clock's).
  - `func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error` — `MaxConcurrentReconciles: 1`.
  - `slack.ErrOldCRD` — "status.delivery was not stored: the installed Incident CRD is older than this version; apply the chart's crds/ directory".
  - `slack.MaxAge = time.Hour`.

Behaviour, in this order for one reconcile (spec "When a message is posted or edited", "`status.delivery`", "Failures", "Never posting twice"):

1. A kept result for this UID (post or close made, status write not confirmed) is written first; nothing else happens until it is stored.
2. No `status.investigation` → nothing.
3. Has `delivery.ts`: refuse (log once per UID, no call) when `channel` differs from the configured one, `ts` is malformed, or another Incident in the cache holds the same `ts`. `closed` → nothing. Otherwise render; phase `Resolved`/`Superseded` → update, reply, store `closed` and the hash; else update when the hash differs.
4. No `ts`: post only when phase is `Firing`, `investigation.completedAt` is less than `MaxAge` before `Now()`, this process has not posted for the UID, the CRD probe passed, and the Incident read through `APIReader` still has no `ts`.
5. The message is `Render` of `investigate.Brief`; when that returns an error, `Unbuilt`.
6. The CRD probe: a server-side dry-run status patch of `delivery` on the incident at hand; if the returned object has no `delivery`, return `ErrOldCRD` and probe again no sooner than 5 minutes later. A pass is remembered for the life of the process.
7. Failures set `state: Failed`, `errorClass`, `attempts+1` and requeue as the Global Constraints say; `Gone` on an update stores `rejected` and never posts again for that incident. Success sets `Delivered`, clears `errorClass`, zeroes `attempts`.
8. Calls to the channel are spaced one second apart through `Wait`.

- [ ] **Step 1: Tests** (envtest + the fake over `httptest`, a fake clock for `Now` and `Wait`; fixtures from the stored investigations used in Task 2):
  - `TestDeliverPostsOnce` — firing + investigation → one message, `Delivered`, `ts` and hash stored; three more reconciles and a `lastReceivedAt` change → still one message, zero edits.
  - `TestDeliverEditsOnAdvice` — advice added → same `ts`, one edit, message holds the model section.
  - `TestDeliverCloses` — Resolved → one edit, one reply, `closed`; then a knowledge change, a late advice and (for a Superseded one) a later Resolved → no further call.
  - `TestDeliverSkips` — no investigation; resolved before posting; investigation completed 61 minutes ago → the fake saw no call. Each is followed by a posted control incident, so "no call" is not vacuous.
  - `TestDeliverRestart` — a second Reconciler value (new process) over the same cluster and fake → no new post.
  - `TestDeliverStaleCache` — the `Client` returns the Incident without `ts` once after the write (constructed), `APIReader` returns the stored one → no second post.
  - `TestDeliverWriteRetried` — the first status patch fails (constructed fault, as `TestAdviceWriteRetried`) → one post, `ts` stored on the next reconcile.
  - `TestDeliverOldCRD` — a CRD without `delivery` installed in a second envtest, as `oldcrd_test.go` does → `ErrOldCRD`, zero calls across three reconciles and a new Reconciler; after the current CRD is applied and the clock passes 5 minutes → one post.
  - `TestDeliverTamperedRecord` — other channel; `ts` `abc`; `ts` of another Incident → zero calls, one log line each.
  - `TestDeliverFailures` — `500` then success → `Failed/unreachable` with `attempts: 1`, then `Delivered`; `429` with `Retry-After: 7` → requeue after 7 s; `invalid_auth` → `Failed/auth`, requeue after 5 m; `message_not_found` on update → `rejected`, never posted again.
  - `TestDeliverStorm` — Review Focus 3.
  - `TestDeliverHostileAlert` — Review Focus 1, end to end.
  - `TestDeliverUnbuilt` — a stored investigation that fails `investigate.Brief` (constructed: an unknown outcome is not storable, so tamper a decision's action ID) → the `Unbuilt` message is posted.
- [ ] **Step 2: Run, see them fail, implement, run `make test-envtest` green.**
- [ ] **Step 3: Commit** (`Deliver briefs to Slack and keep each message current`).

### Task 5: The `slack` command and the chart

**Files:**
- Modify: `cmd/olorin/main.go`, `cmd/olorin/main_test.go`, `internal/slack/` (add `manager.go`), `charts/olorin/values.yaml`, `charts/chart_test.go`.
- Create: `charts/olorin/templates/slack-deployment.yaml`, `slack-serviceaccount.yaml`, `slack-role.yaml`, `slack-rolebinding.yaml`.

**Interfaces:**
- Produces:
  - `slack.Options{Namespace string; Config *config.Config; Knowledge *investigate.Knowledge; MetricsAddr, HealthAddr string; LeaderElect bool; Registerer prometheus.Registerer; SkipNameValidation bool}`; `func NewManager(restCfg *rest.Config, opts Options) (ctrl.Manager, error)` — cache limited to Incidents in `Namespace`, leader-election ID `olorin-slack`.
  - Command `olorin slack --config --namespace --knowledge --metrics-addr --health-addr --leader-elect` (defaults as `controller`); errors `slack requires a slack block in the configuration` and `slack requires --knowledge`.
  - Values: `slack: {enabled: false, existingSecret: "", resources: {…as the operator's}}`.

- [ ] **Step 1: Command tests** in `cmd/olorin/main_test.go`: the two refusals; usage text lists `slack`; `controller` with a `slack` block starts without reading the token file (the file does not exist in the test).
- [ ] **Step 2: Implement `NewManager` and the command; run green.**
- [ ] **Step 3: Chart tests** in `charts/chart_test.go`:
  - `TestNoSlackByDefault` — the default render has no object named `*-slack` and is byte-identical to the render before this task for every other object (compare with `slack.enabled=false` explicitly set).
  - `TestSlackRendersItsOwnIdentity` — with `slack.enabled`, `config.slack` and knowledge: a Deployment running `slack` with `--leader-elect`, its own ServiceAccount, the config and knowledge ConfigMaps and only the Slack Secret (key `token` at `/etc/olorin/slack/token`); the operator's Deployment mounts no Slack Secret; the Slack Deployment mounts no tokens Secret.
  - `TestSlackRoleIsExact` — the Role's rules are exactly: `get, list, watch` on `incidents`; `patch` on `incidents/status`; `create, patch` on `events`; `get, create, update` on `leases` restricted to `resourceNames: [olorin-slack]` where Kubernetes allows it (`create` cannot be restricted by name). No rule in any target namespace.
  - `TestSlackRoleIsSufficient` — in envtest, as `TestRoleIsSufficient`: with that Role a client can list Incidents and patch a status; it cannot read a Deployment, a Secret or a ConfigMap.
  - `TestSlackMisconfigurationFailsRender` — `slack.enabled` without `config.slack`, without `slack.existingSecret`, or without knowledge → `helm template` fails with a message naming what is missing.
  - `TestSlackSecurityContext` — same hardening as `TestDeploymentSecurityContext`.
- [ ] **Step 4: Write the templates and values, run `make chart-lint` and `make test-envtest` green.**
- [ ] **Step 5: Commit** (`Add the slack command and its Deployment to the chart`).

### Task 6: Demo, acceptance run and README

**Files:**
- Modify: `examples/demo/manifests/demo.yaml` (a `demo-slack` Deployment and Service running `demo slack-fake`, token and channel synthetic), `hack/demo-e2e.sh`, `README.md`, `Makefile` comment of `demo-e2e`, `docs/superpowers/specs/2026-12-05-slack-delivery-design.md` (status line → implemented).

- [ ] **Step 1: The script.** Install the chart with `slack.enabled=true`, `config.slack` pointing at `http://demo-slack.staging-demo.svc:8080` and a Secret created by the script. Add helpers that read `GET /messages` through the existing port-forward pattern. Assertions:
  - A: after the assessment is stored, exactly one message; its `ts` equals `status.delivery.ts`; its blocks hold the proposed change and the model section; `Edits ≥ 1`.
  - B: two messages in total; A's message says Resolved and has exactly one reply; B's holds `reporting 19` and the next-step read.
  - C: three messages; C's lists missing evidence.
  - D: four messages; D's holds the "not available" line.
  - New check after D: delete the Slack pod, wait for the new one to be ready and for `Calls()` to stop changing across two polls, then assert still four messages and no new reply.
  - `DEMO_E2E_BREAK=slack`: `demo-slack` starts with another token, so A must fail on `status.delivery.state` (`Failed`, class `auth`) — proves the checks can fail. The existing break modes keep working.
  - With `SLACK_TOKEN_FILE` and `SLACK_CHANNEL` set, the chart points at Slack itself, the fake is not consulted and only `status.delivery` (state `Delivered`, a well-formed `ts`, `closed` on resolved ones) is asserted. The token is passed to the cluster as a Secret created from the file, never echoed, and the channel is not printed.
- [ ] **Step 2: Run `make demo-e2e` (own kubeconfig; `KUBECONFIG=/nonexistent-kubeconfig` exported) until it passes; run `DEMO_E2E_BREAK=slack make demo-e2e` and see it fail on the named assertion; run `make e2e`.**
- [ ] **Step 3: README.** A "Slack" section: what it does; the app manifest (bot scope `chat:write`; invite the bot to the channel); the configuration block and chart values; exactly what is sent and what is not; the duplicate window; the one-hour rule; the old-CRD rule; that a closed message is final; that Slack stores what it receives; that this stage was verified against a fake of Slack's API and what a first real post should be checked for (hostile text stays literal, the look, error names). Update the Status paragraph and the `make demo-e2e` description and run time.
- [ ] **Step 4: Commit** (`Run the demo with Slack delivery against a fake of its API`).

## Notes for whoever runs the plan

- `make demo-video` is not part of this plan; the recording is not re-made.
- `golangci-lint` v2.15.0 runs through `go run`; if a worker's permissions refuse it, the controller runs it at each task's end.
- Do not edit `hack/demo-e2e.sh` while it is running: bash reads the file as it goes.
