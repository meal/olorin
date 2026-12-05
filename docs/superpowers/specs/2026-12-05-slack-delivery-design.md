# Slack delivery: one message per incident, kept current (Stage 4) — design

Status: approved by the user; implemented.

## Intent

After Stage 3 a brief exists only when someone runs `olorin brief <incident>`.
The on-call engineer still learns about the alert elsewhere and has to know
that a brief is waiting.

This stage delivers the brief. A separate process, `olorin slack`, posts one
message per incident to a Slack channel and keeps that message current: when
the model assessment arrives, when the alert is delivered again, when the
alert resolves, and after a restart. It only sends. Buttons, approvals and
roles come with the supervised action.

## Goals

- One Slack message per incident episode. Everything that changes later edits
  that message; nothing posts a second one.
- The Slack token lives only in the Slack process. That process can read
  Incidents and write their status, and nothing else in the cluster.
- The operator behaves exactly as today whether Slack is configured, slow,
  down or misconfigured.
- Text that came from outside (alert names, labels, event text, model text)
  can never mention a user or channel, forge a link or change formatting.
- The demo and CI run without a Slack workspace or account.

## Non-goals (later stages)

- Buttons, approvals, roles of recipients, per-user access.
- Receiving anything from Slack: Socket Mode, slash commands, an app-level
  token, "investigate on request".
- More than one channel, routing by service or severity, direct messages.
- A snapshot of runbooks; logs (Loki).
- Replacing the alert notification: an incident that was never investigated
  is not posted (Grafana still notifies as it does today).
- Reading the channel. The bot needs no `*:history` scope.

## Anti-goals

- A Slack failure delaying or changing an investigation or an assessment.
- A flood: a post for every repeat delivery of an alert, or a backlog of old
  incidents posted when Slack delivery is first switched on.
- The raw evidence table, recorded event text, addresses or tokens in a
  channel.
- A test suite that only passes against a fake that accepts anything.

## What Slack's API does (read from its documentation, 2026-12-05)

- `chat.postMessage` (bot scope `chat:write`) returns the message's `channel`
  and `ts`; the pair identifies the message. About one message per second per
  channel; over the limit it answers HTTP 429 with `Retry-After` seconds.
- `chat.update` (same scope, 50+ calls a minute) edits a message the bot
  posted. Sending `blocks` and `text` replaces both.
- `thread_ts` set to a message's `ts` makes a reply in its thread.
- A message holds at most 50 blocks; a section block's text at most 3000
  characters; a header block's text at most 150; `text` is cut at 40,000
  characters.
- A `plain_text` text object is the documented way to switch formatting off.
  The documentation does not say outright that `<@U…>`, `<!channel>` and
  `<http://…|label>` stay literal in it, and does not say who is notified of
  a thread reply. Both are settled only by a real workspace (see Risks).
- An incoming webhook cannot edit a message, so it cannot meet the first goal.
- Posting to a public channel the bot has not joined needs `chat:write.public`;
  otherwise the bot is invited to the channel.
- Message metadata could carry the incident's ID, but the documentation
  contradicts itself on whether a bot token may send it, and reading it back
  needs a history scope. It is not used.

## Approaches

1. **A separate process, `olorin slack` (chosen by the user).** Same image,
   its own Deployment, ServiceAccount and token Secret. Costs a second
   Deployment in the chart. The token is kept away from the process that
   holds the Prometheus token and reads the cluster, and the approval stage
   adds to this process instead of splitting it out later.
2. **A fourth controller inside the operator.** Least code; every credential
   in one process, and the split has to be done anyway for approvals.
3. **Incoming webhook.** Simplest to configure; cannot edit a message.

## Design

### The process

`olorin slack --config FILE --knowledge DIR [--leader-elect] [--metrics-addr ADDR] [--health-addr ADDR]`

A controller-runtime manager with one controller, the delivery controller,
which watches Incidents in the operator's namespace. It needs the knowledge
directory because rendering a brief resolves catalogue and playbook names
(the same `investigate.Brief` that `olorin brief` uses). It has its own
leader-election Lease, so two replicas never both post.

### Configuration

A new optional block in the same configuration file:

```yaml
slack:
  channel: C0123456789          # channel ID, not a name
  tokenFile: /etc/olorin/slack/token
  apiURL: https://slack.com/api # optional; the demo points it at a fake
```

- `channel` must match `^[CG][A-Z0-9]{8,}$`. `tokenFile` is required and must
  lie under `/etc/olorin/slack/`. `apiURL` is checked like the Advisor's URL
  (http or https, no credentials, no query).
- The operator parses the block but never opens the token file and makes no
  call to Slack. Nothing wrong inside the block stops the operator: a value
  that fails the checks above, an unknown key, a key given twice, or a
  `slack` value that is not a mapping is logged once at start and the
  operator runs as without the block, while `olorin slack` refuses to start
  with that error. The rest of the file is as strict as before (an unknown
  or repeated key elsewhere fails the load), and so is YAML syntax anywhere
  in the file.
- `olorin slack` refuses to start without the block or without `--knowledge`.
- The token is read from the file on every call, as the other tokens are, so
  a rotated Secret is picked up without a restart.

### When a message is posted or edited

- **Post** when the incident has `status.investigation`, its phase is
  `Firing`, it has no `status.delivery.ts`, and the investigation completed
  less than one hour ago (a constant). The age limit is what keeps a backlog
  out of the channel when delivery is first switched on: long-firing
  incidents investigated earlier are not posted, and neither is anything that
  resolved before it was posted. An incident investigated while the Slack
  process was down for less than an hour is still posted after it returns.
- **Edit** when the incident has a `ts`, is not closed (below), and the
  rendered message's hash differs from `status.delivery.hash`. The hash
  covers the blocks and the fallback text, so a repeat delivery of the alert
  that changes nothing visible makes no call. This is how the model
  assessment appears: it arrives up to the Advisor's budget after the post.
- **Close** when the phase of a posted incident turns to `Resolved` or
  `Superseded`: the message is edited once more (its headline changes), one
  reply is posted in its thread (`Resolved at 10:42 UTC.` or `Superseded by a
  newer episode.`, without `reply_broadcast`), and `status.delivery.closed`
  is set. The reply leaves a dated line in the thread; whether it notifies
  anyone depends on who follows the thread.
- The reply is sent only after a `chat.update` of the same `ts` succeeded in
  the same pass; the close always sends that update, even when the message
  is unchanged.
- **A closed message is never touched again.** A later image, a changed
  playbook, an assessment written after the resolution, or a superseded
  episode that later resolves change nothing in Slack; `olorin brief` shows
  the current state. Without this rule a knowledge change would re-edit every
  retained message at once.
- While an incident is firing, a knowledge change does edit its message (the
  brief then carries its "procedure changed" notice, which is accurate).

### The message

Rendered by a new renderer in `internal/slack` from the same `brief.Brief`
value the text renderer uses, after the same `brief.Validate`. If the brief
cannot be built or validated, the message is the headline and
`The brief could not be built; run olorin brief <name> for the reason.`

Blocks, in order:

1. Header: `🔴 Firing` / `✅ Resolved` / `⚪ Superseded`, alert name, service,
   environment; cut to 150 characters.
2. Impact.
3. Facts, each with its evidence IDs.
4. Hypothesis of the playbook, if any.
5. Model assessment, with its "not verified, may be wrong" label, or the
   "not available" / "withheld" line.
6. Missing evidence, if any (IDs and state, one line each).
7. Next step.
8. Context line: procedure name and version, incident name,
   `olorin brief <name>` for the full brief.

Left out on purpose: the timeline (recorded event text), the evidence table
with its source references, the alert's raw labels.

Safety and size:

- Every text object is `plain_text`, never `mrkdwn`: Slack's way to switch
  formatting off. Because the documentation does not promise that mentions
  and links stay literal there, text that came from outside (alert name,
  service, environment, labels, playbook hypothesis, model sentences) also
  has `<` and `>` replaced by `‹` and `›` before it is placed in a block, so
  the sequences Slack would parse cannot occur at all. The fallback `text`
  (shown in notifications) is one line (phase, alert name, service) with the
  same replacement and `&` escaped, and is sent with `mrkdwn=false`, so
  Slack neither formats nor links it.
- `unfurl_links` and `unfurl_media` are false.
- A section is cut at 2,900 characters with `… (cut; see olorin brief)`. The
  layout makes at most nine blocks, well under the limit of 50. The renderer is tested with the
  largest stored investigation the CRD allows.

### `status.delivery`

```
delivery:
  channel: C0123456789
  ts: "1733400000.000100"
  hash: sha256:…            # of the last delivered blocks and text
  deliveredAt: <time>
  closed: true              # the Resolved/Superseded reply was sent
  state: Delivered | Failed
  errorClass: unreachable | timeout | rate_limited | auth | channel | rejected
  attempts: 3               # consecutive failures, reset on success
```

Written only by the Slack process, with a status merge patch that touches
only `delivery`. The operator's controllers already preserve fields they do
not own (they patch, or update with conflict detection).

Stored values are not trusted to steer the bot, since anyone who may patch an
Incident's status can change them:

- `ts` must match `^[0-9]{10}\.[0-9]{6}$`, and `channel` must equal the
  configured channel; otherwise the incident is neither edited nor posted
  again, and this is logged once. So after the configured channel changes,
  messages in the old channel are no longer edited; new incidents go to the
  new one.
- A `ts` claimed by two Incidents is edited for neither.
- What remains: someone who can patch status can make the bot stop editing a
  message, edit one of its own messages in the configured channel with
  another incident's brief, or, by setting `closed` back to `false`, make it
  edit a closed message again and add another closing reply under it. A
  reply follows only an edit of the same `ts` that succeeded, and Slack
  refuses to edit a message that is gone or not the bot's own, so no reply
  lands under anyone else's message. They cannot make it write anywhere
  else.
- If another writer removes `status.delivery` (an operator binary older than
  this stage doing a full status update during the upgrade), the process
  writes back the record it last stored for that Incident, without calling
  Slack. A new process has no such record and posts again if the incident
  is still due a first message.

### Failures

- **Slack unreachable, slow, or 5xx:** `Failed` with `unreachable` or
  `timeout`; retried with backoff from 5 s to 5 min. Each call has a 10 s
  timeout.
- **429:** `rate_limited`; retried after `Retry-After`, at most 5 min. Calls
  to one channel are also spaced one second apart, so an alert storm drains
  at Slack's pace.
- **`invalid_auth`, `token_revoked`, `account_inactive`, `missing_scope`:**
  `auth`. **`channel_not_found`, `not_in_channel`, `is_archived`:** `channel`.
  Retried every 5 min only: these need a person.
- **`message_not_found`, `cant_update_message` on an edit** (someone deleted
  the message): `rejected`; no new message is posted for that incident.
- **Any other `ok: false`:** `rejected`, retried every 5 min.
- Slack's error text, with the reasons in its `response_metadata.messages`,
  goes to the log, cleaned and cut; only the class is stored. Metrics count
  posts, edits and failures by class.

### Never posting twice

The order is: post, then store `ts`.

- **A stale cache** could show an incident without the `ts` that was just
  stored. Before every post the Incident is read from the API server, not the
  cache, and every UID posted by this process is remembered until the
  Incident is gone; either check stops a second post.
- **The status write fails** (conflict, API server away): the result is kept
  in memory with the UID and written on the next reconcile. Same pattern as
  the Advisor.
- **The CRD is older than this stage** (it prunes `delivery`; Helm does not
  upgrade CRDs, so this is the expected state right after an upgrade): the
  process must post nothing at all, or every restart would post every firing
  incident again. Before its first post, and again every 5 minutes while the
  answer is no, it sends a server-side dry-run patch of `status.delivery` and
  checks that the field comes back. Until it does, nothing is posted and the
  existing old-CRD error is reported.
- **The process dies between Slack's answer and the status write:** after the
  restart the incident has no `ts` and is posted again. A process that is
  told to stop still writes what Slack accepted (the write is not tied to
  the cancelled reconcile, and has 5 s); only a crash loses it.
- **A post times out (10 s) or gets a 5xx although Slack accepted it:** the
  process cannot tell this from a post that failed, records `timeout` or
  `unreachable`, and posts again on the retry.

These are the two ways a duplicate can appear. The closing reply is a
`chat.postMessage` too, and a second reply can appear by the same two
mechanisms: the process dies after the reply and before `closed` is
stored, or the reply times out or gets a 5xx although Slack accepted it. Closing them would mean
reading the channel's history (a `channels:history` scope: the bot would read
people's messages) or message metadata (unreliable, see above). They are
accepted and documented.

### Chart

`slack.enabled: false` by default. When true the chart adds:

- a Deployment running `olorin slack` (one replica, leader election on), with
  the operator's ConfigMap and knowledge ConfigMap mounted, and the Secret
  named by `slack.existingSecret` (key `token`) mounted at `/etc/olorin/slack`;
- a ServiceAccount, and a Role in the operator's namespace: `get`, `list`,
  `watch` on Incidents, `patch` on `incidents/status`, `create` and `patch` on
  Events, and what leader election needs on its own Lease.

The operator's Deployment does not mount the Slack Secret. The Slack process
gets no access to target namespaces and does not mount the tokens Secret.
`slack.enabled` without `config.slack` or without knowledge fails at render
time with a message.

### Demo and CI

- `demo slack-fake --listen ADDR`: a small server that implements
  `chat.postMessage` and `chat.update` strictly — it checks the bearer token,
  the channel, that `blocks` parse and respect Slack's limits (50 blocks,
  3000 characters a section, 150 a header, only `plain_text`), that an edit
  names an existing `ts` —
  and serves what it holds at `GET /messages` for assertions. It can be told
  to answer 429 or an error for the next N calls.
- `make demo-e2e` installs the chart with `slack.enabled` against the fake
  and asserts, per scenario: one message per incident; scenario A's message
  shows the proposed change; after the assessment the same `ts` holds the
  model section; after the next episode fires, the previous message says
  Resolved and has one reply. A new check restarts the Slack pod and asserts
  that the new process made no call: the fake's call count, its messages,
  their edits and their replies are unchanged.
- A real workspace is opt-in: `SLACK_TOKEN_FILE` and `SLACK_CHANNEL` make the
  demo post there instead of to the fake; then only `status.delivery` is
  asserted.
- The README gains a "Slack" section: the app manifest (one scope,
  `chat:write`), what is sent to Slack and what is not, the duplicate window,
  and that Slack stores what it receives.

### Versions

`github.com/slack-go/slack`, latest release at build time (v0.36.0 on
2026-12-05), for the Web API client. Go 1.27.4 and the other pins unchanged.

## Risks

- **Verified against a fake only.** Without a real workspace, the fake is
  written from Slack's documentation and has its blind spots; in the last
  stage a real model found two faults no test had. What a real workspace
  would settle: that hostile text stays literal, how the message looks, who a
  thread reply notifies, and the real error names. Until then the README says
  the first real post is the user's.

## Tests

- Renderer: goldens for scenarios A, B, no procedure, Prometheus down, model
  failed, resolved; hostile strings (`<!channel>`, `<@U1>`, links, emphasis,
  control characters) in every outside field; the largest investigation.
- Controller (envtest and the fake): post once; edit on assessment; no call
  when nothing visible changed; close edits and replies once; nothing after
  close (knowledge change, late assessment, superseded then resolved);
  resolved before first post is never posted; an investigation older than an
  hour is not posted; a stale cache does not post twice; write failure then
  retry posts once; old CRD posts nothing, then posts after the CRD is
  applied; tampered `channel`, malformed `ts` and a `ts` shared by two
  Incidents make no call; 429 honoured; auth and channel errors back off;
  deleted message is not reposted.
- Configuration and chart: the block's validation; the rendered Role holds
  exactly the rules above; the operator's pod has no Slack Secret.
- Fake: rejects what Slack rejects (bad token, 51 blocks, a section over
  3000 or a header over 150 characters, `mrkdwn`, unknown `ts`).

## Size and delivery

One plan, roughly six tasks: configuration and status field; renderer;
client and fake; delivery controller; chart and command; demo, acceptance run
and README.

Scope verdict: about right. Left out to avoid over-building: metadata and
history look-ups, several channels, receiving anything, a minimal message for
incidents that were never investigated.

## Calls made by the author, not yet confirmed by the user

1. A rare duplicate message or closing reply is accepted, in exchange for a
   bot that cannot read the channel: after a crash between Slack's answer
   and the status write, or after a post or reply that timed out or got a
   5xx although Slack accepted it, and was retried.
2. Only investigated incidents are posted; Olorin does not replace the alert
   notification.
3. One channel for everything in this stage.
4. The message leaves out the timeline and the evidence table; the full brief
   stays behind `olorin brief`.
5. All text is `plain_text`, and `<` `>` in outside text become `‹` `›`: no
   bold, no links, in exchange for no injection.
6. Closing posts one plain thread reply, not broadcast to the channel; the
   assessment is a silent edit.
7. A message someone deleted is not posted again.
8. The channel is given by ID; a changed channel applies to new incidents.
9. `slack-go/slack` instead of a hand-written client for two calls, because
   the approval stage needs its Socket Mode.
10. The Slack process may patch the whole status of an Incident (Kubernetes
    cannot limit a patch to one field); it only writes `delivery`.
11. Only incidents investigated within the last hour are posted (no backlog
    on first install; a longer outage of the Slack process skips them).
12. A closed message is final: nothing edits it later, not even a late
    assessment or a superseded episode that resolves.
13. With an old CRD nothing is posted at all until the CRD is applied.
14. After the configured channel changes, messages in the old channel are no
    longer edited.

## Left to the builder

Exact wording and emoji of the message; package layout within
`internal/slack`; metric names; how the per-channel spacing is implemented;
the fake's control endpoint.
