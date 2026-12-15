# Thornhill

Single-operator voice desk for a Hermes Agent fleet. A `gpt-realtime-2.1`
front desk takes voice, dispatches work to Hermes Agent instances (backed
by OpenAI models), relays their questions, and announces results — the
GPT-Live delegation pattern, self-hosted, with an open agent harness in
the back office.

```
Browser ══ WebRTC audio ═══════════► OpenAI Realtime (gpt-realtime-2.1)
   │                                          ▲
   └─ WS control → Gateway ══ sideband WS (call_id)
                      │  ▲
                 Event Bus ◄──── webhooks (Hermes hooks/cron)
                      │  │
                     UI  Dispatcher (Postgres + River)
                          │
                    Agent Bridge ── Runs API + SSE ───────► Hermes Agent
                                                          (fleet VM → OpenAI)
```

One OpenAI API key, held server-side only. The browser posts its SDP
offer to `/offer`; the gateway relays it to `POST /v1/realtime/calls`,
captures the `call_id` from the `Location` header, and attaches a
sideband WebSocket to run the session. No ephemeral key minting, no key
in the browser. Audio flows browser↔OpenAI directly.

## Run it

```sh
umask 077
{
  printf 'THORNHILL_DB_PASSWORD=%s\n' "$(openssl rand -hex 32)"
  grep -v '^THORNHILL_DB_PASSWORD=' .env.example
} > .env
chmod 600 .env
# Set OPENAI_API_KEY in .env. Keep the generated database password stable.
# Default host exposure is loopback. For an intentional tailnet deployment:
# THORNHILL_BIND_ADDR=100.x.y.z docker compose up --build -d
docker compose up --build -d
# open http://127.0.0.1:8787 — select Resume voice
```

`THORNHILL_DB_PASSWORD` must be exactly 64 lowercase hexadecimal characters so
it is safe in the PostgreSQL URL without a second encoding layer. It is a
per-deployment secret: do not commit, print, or regenerate it on routine deploys.
The CI-gated deployer rotates the persisted PostgreSQL role to this value only
after the old application stops, journals every destructive phase for restart
recovery, and uses the same credential override if it must roll back to the prior
image. It refuses environment files readable by group/other.

If this host already has a `thornhill-db-1` volume initialized by a release that
predates `THORNHILL_DB_PASSWORD`, rotate that existing role once before using
`docker compose up` directly (the CI-gated deployer performs this automatically):

```sh
docker start thornhill-db-1
while IFS='=' read -r key value; do
  [ "$key" = THORNHILL_DB_PASSWORD ] && printf '%s\n' "$value"
done < .env | scripts/rotate-postgres-role-password.sh thornhill-db-1
docker compose up --build -d
```

The database entrypoint validates the credential before initializing a fresh volume,
and the application validates it again at startup. A shape-valid password that has
not been rotated into an existing volume still fails authentication rather than
falling back to the former repository-known value.

With `HERMES_BASE_URL` unset, a stub worker fakes a 90-second job
(including one clarifying question halfway) so the entire voice loop —
dispatch, needs_input relay, completion announcement, park/resume — can
be exercised with only an OpenAI key. Point `HERMES_BASE_URL` at a
Hermes Agent API server ([docs](https://hermes-agent.nousresearch.com/docs))
to go live.

Microphone capture requires a browser secure context. For a tailnet deployment,
keep the app on loopback and terminate HTTPS with Tailscale Serve rather than
opening it directly over plain HTTP:

```sh
# If Hermes also remains loopback-only on this Linux host, set:
# HERMES_BASE_URL=http://127.0.0.1:8642
# Then use the host-integration override so the app can reach Hermes while
# Postgres remains containerized on a high loopback port.
docker compose -f docker-compose.yml -f docker-compose.host.yml up --build -d
tailscale serve --https=8787 --bg http://127.0.0.1:8787
# open https://your-host.your-tailnet.ts.net:8787
```

Dev mode: `make run` (Go on :8787) plus `make web` (Vite with HMR).
The production UI is same-origin by default. For Vite development, set
`ALLOWED_ORIGINS=localhost:5173` (or a similarly narrow explicit origin) in
`.env`; cross-origin WebSockets and SDP offers are rejected otherwise.

### Installable PWA and Web Push

The production UI includes a manifest and a notification-only service worker, so
it can be installed as a standalone PWA over HTTPS. Web Push is optional and
fail-closed: leave all `PUSH_VAPID_*` variables empty to disable it, or configure
one persistent VAPID pair and contact URI together. Generate a pair once and
append it to the untracked deployment environment without printing the private
key to the terminal:

```sh
umask 077
go run ./cmd/vapid-keygen -subject mailto:operator@example.com >> .env
```

Do not regenerate the pair on each deploy: existing browser subscriptions are
bound to its public key. The public key is intentionally exposed by
`GET /api/push/config`; the private key remains server-side and must not be
committed or logged. Startup rejects malformed, partial, or mismatched key
configuration.

After deployment, open Thornhill over HTTPS and select **Enable alerts**. On
iPhone/iPad, install the PWA to the Home Screen first; notification permission is
available only to installed web apps. Subscription endpoints are bearer
capabilities: Thornhill accepts them only through browser writes whose canonical
scheme and host exactly match the trusted external request origin; the transport
scheme comes only from TLS or the loopback Tailscale Serve hop, never a client's
absolute-form URL or remote proxy header. Thornhill never returns or logs the
capability, rejects non-public destinations, and deletes it on explicit
unsubscribe. Provider requests bypass environment proxies, do not
follow redirects, and re-check resolved addresses before dialing. A provider
`404`/`410` disables the endpoint automatically.

Notifications are deliberately sparse and generic on the lock screen: job
completion, failure, input, approval, and parked-approval transitions only. Job
names, prompts, commands, errors, and result text remain inside Thornhill. While
a live voice session is attached, OS push delivery is suppressed and the durable
attention item is spoken at the next safe lull. When parked or absent, delivery
uses a PostgreSQL outbox. Network failures, provider `429`, and `5xx` responses
retry with bounded backoff for at most six attempts; other permanent responses
are recorded without retry. A call becoming live cancels an in-flight Push
attempt and releases the lease. Push is a best-effort attention channel only: it
never changes job state or grants authority. Interrupted or inaudible briefings
are retried while the call survives; unacknowledged items remain available for
the next spoken resume briefing after disconnect.

### CI-proven live revision

Production images embed the full Git commit and expose it at `GET /api/status`.
A normal local build deliberately reports `unversioned`; it must not be confused
with a CI-corresponding deployment.

### Operator-installed CI release bundles

The deployment authority is the local operator, not GitHub Actions. Do not install
or re-enable `scripts/install-ci-autodeploy.sh`; the old GitHub-polling timer is
retired on the Thornhill host. CI still builds, scans, runtime-qualifies, and
exports the exact image archives, but it does not access the server, its Docker
engine, its database, or its credentials.

A successful protected-main CI run publishes an artifact named
`thornhill-release-<full-SHA>`. It contains the exact app and PostgreSQL OCI
archives, the source/image manifest, `SHA256SUMS`, CycloneDX SBOMs, the Compose
models, a non-hidden `compose/env.example` template, and the local installer.
The bundle is not rebuilt on the host. The installer uses `docker load` and
a `docker compose up --no-build`; it never uses
`gh`, GitHub API calls, registry pulls, SSH, or remote deployment credentials.

On an operator workstation, download the artifact from the exact successful
protected-main run and transfer the resulting directory to the host through an
approved local path:

```sh
gh run download RUN_ID \
  --repo qiviut/thornhill \
  --name thornhill-release-FULL_SHA \
  --dir /tmp/thornhill-release-FULL_SHA
# Transfer /tmp/thornhill-release-FULL_SHA to the host by the approved local method.
```

On the host, first verify without changing containers or loading images:

```sh
bash ./install-release.sh \
  --bundle /path/to/thornhill-release-FULL_SHA \
  --env-file /home/operator/projects/thornhill/.env \
  --expected-sha FULL_SHA \
  --check-only
```

Then install deliberately, preserving the existing `.env`, Compose project name,
PostgreSQL volume, application volume, and runtime hardening:

```sh
bash ./install-release.sh \
  --bundle /path/to/thornhill-release-FULL_SHA \
  --env-file /home/operator/projects/thornhill/.env \
  --expected-sha FULL_SHA \
  --local-app-url http://127.0.0.1:8787/ \
  --local-status-url http://127.0.0.1:8787/api/status \
  --public-app-url https://your-host.your-tailnet.ts.net:8787/ \
  --public-status-url https://your-host.your-tailnet.ts.net:8787/api/status
```

The version-2 image manifest records portable SHA-256 image configuration IDs,
not Docker's backend-dependent `.Id` value. Before loading, the installer checks
each archive's config digest, expected tag, and revision. After loading, it
re-exports the images and checks the same config identities again; the config
binds the root filesystem diff IDs. Version-1 manifests are rejected rather
than reinterpreting an index digest as a config digest. The installer also checks
image revision labels and bundle checksums before replacing services. It checks
the current deployment and configured database credential, pauses new
dispatches, refuses to proceed while
work is active, creates a bounded local PostgreSQL recovery snapshot, stops the
application before PostgreSQL, recreates both services without a build, and
verifies both status paths, the application binary, database health, and database
hardening. Verification fails closed on each required check; replacement and
rollback use only the locally loaded images. If a target start fails, rollback
re-checks and stops the target application before PostgreSQL before recreating
the previous images; a failed clean stop leaves dispatch paused for operator
recovery. A failed replacement attempts to restore the previous local image
references and leaves dispatch paused if rollback cannot be verified. A verified
rollback records a non-secret `failed.json` quarantine marker; retrying that exact
revision requires an explicit `RETRY_FAILED=1` after operator review. An unresolved
`transition.json` blocks subsequent installs until recovery is addressed.

Receipts and transition state are stored under
`~/.local/state/thornhill-local-release/`; recovery snapshots remain in its
`recovery/` directory. The host-local `.env` is never copied into the bundle or
sent to GitHub. The older registry-based controller and its source files remain
in the repository only as historical/rollback reference until their separate
cleanup change is reviewed.

## Verification and maintenance

```sh
gofmt -w .
go vet ./...
go test -race -covermode=atomic -coverprofile=/tmp/thornhill-coverage.out ./...
python3 scripts/check-coverage.py --profile /tmp/thornhill-coverage.out --require thornhill/internal/bridge=75
go tool staticcheck ./...
go tool govulncheck ./...
go tool actionlint .github/workflows/*.yml
FUZZTIME=5s scripts/test-fuzz.sh
go test -tags=integration -run '^TestProviderProcessConformance$' ./internal/dummyopenai
(cd web && npm ci --ignore-scripts && npm run check && npm run lint && npm run build && npm audit --audit-level=high)
docker buildx build --check .
docker buildx build --pull --load --build-arg THORNHILL_REVISION=0123456789abcdef0123456789abcdef01234567 --tag thornhill:local .
docker buildx build --pull --no-cache --load --build-arg THORNHILL_REVISION=0123456789abcdef0123456789abcdef01234567 --file Dockerfile.postgres --tag thornhill-postgres:ci .
scripts/test-container-hardening.sh thornhill:local thornhill-postgres:ci
scripts/test-postgres-integration.sh
scripts/test-local-recovery.sh
scripts/test-local-release.sh
scripts/run-security-scans.sh thornhill:local thornhill-postgres:ci
scripts/check-ci-policy.sh
```

GitHub Actions runs formatting, Go and web static analysis, known-vulnerability
and secret scans, race-enabled tests, short authority/protocol fuzz campaigns,
an ephemeral deterministic model-provider process, both final container builds,
runtime-hardening checks, randomized PostgreSQL migration/concurrency tests,
Compose validation, image scans, and CycloneDX SBOM generation on every push and
pull request. Its Go and Node setup versions are derived from the Dockerfile, so
Docker updates are tested with the same toolchains they change. A weekly workflow
gives every fuzz target a longer campaign and preserves minimized failures.
Dependabot checks Go tools/modules, npm packages and Biome rules, Dockerfiles,
production and scanner Compose images/rule engines, and GitHub Actions daily,
grouped into one pull request per ecosystem. A privileged `workflow_run` lane may
approve only an open, same-repository `dependabot[bot]` PR to `main` at the exact
SHA that read-only CI passed; it never checks out PR code. A second lane then
squash-merges that same SHA, so dependency currency is unattended. Reviewing and
merging are separated so only the merge lane can write to the protected branch,
and that lane runs no third-party actions, re-derives its own guards, and binds
the request to the tested commit; branch protection remains the decider. Open
Dependabot PRs therefore indicate breakage rather than pending review.

A separate weekly lane scores the repository's own supply-chain posture with
OpenSSF Scorecard and files regressions as code-scanning alerts. It is advisory
by design: branch protection still requires exactly one check, and result
publication is disabled so the lane needs no OIDC token. A repository-level
Actions policy admits only GitHub-authored actions plus explicitly vetted
exceptions and requires full-SHA pinning; `cipolicy` asserts the pinning half
locally, so a mutable reference fails review rather than failing a workflow at
startup after merge.

PR CI is intentionally secretless. The checked-in branch-protection policy,
publication procedure, future trusted-promotion rules, randomized-test policy,
and dummy-provider scope are documented in [docs/ci-security.md](docs/ci-security.md).
Container design, scanner scope, update coverage, and the primary-source review
are documented in [docs/container-security.md](docs/container-security.md).

## Using the desk

**Resume voice** starts the microphone and the Realtime session. **Mute** keeps
the desk audible. **Park** releases the call while delegated jobs continue.
The connection indicator tracks the gateway control link separately from voice.

The transcript keeps up to 100 lines in this tab. Scroll up to pause following,
or select **Latest** to catch up. Type a draft at any time. Sending requires a
connected control link and a live or quiet session. If the socket cannot send,
the draft stays in the field. A local transcript entry indicates submission to
the socket, not a delivery receipt. Reloading clears unsent drafts.

The job board starts on **All**, with decisions and questions first. **Attention**
includes unresolved parked approvals and indeterminate decisions. **Active**
shows queued and running jobs. **History** shows other terminal jobs. Search
matches names, questions, commands and results in the current view. Selecting
**Attention** clears the search. The board reflects recent gateway events and
keeps up to 50 terminal jobs in memory. It is not a database history browser.

## Session lifecycle

PARKED is the canonical state; a live call is a disposable
materialization of it.

```
LIVE ──30s no speech──► QUIET ──park request / idle──► PARKING ──drained──► PARKED
  ▲                       │ speech                    │ response/audio/tool      │
  └───────────────────────┘                           └──────── waits ───────────┘
                                                        tap → new call ─────────▲
```

`PARKING` is visible in the browser as **Finishing audio…**. The browser disables
new microphone input but keeps the peer connection and remote audio attached
until the server confirms that response generation, output audio, user speech,
and tool work are idle. A 30-second safety bound cancels only the disposable
Realtime response and completes Park if a lifecycle event or front-desk tool
wedges; durable Hermes jobs continue. After server confirmation, the browser
additionally observes the remote RTP audio level for a quiet window (bounded to
2.5 seconds) before it displays **Session parked** and tears down WebRTC; a stale
completion cannot close a replacement call.
Guards include a 2-minute grace
after a job question is voiced. Mute alone is announce-only mode (the
desk can still speak); mute+hidden or 10 minutes of mute parks. The
57-minute rollover (60-minute API cap) parks and auto-redials —
invisible in practice. A rolling digest still supplies conversational context,
but noteworthy transitions also enter an immutable PostgreSQL attention outbox.
On resume, one Desk instance leases pending items, injects their quoted data as
untrusted context, and asks the model to brief the operator proactively. Rows are
acknowledged only after the exact correlated Realtime response reports
`completed` and its matching output-audio buffer reports started then fully
stopped. Cleared, interrupted, text-only, failed, stale, and disconnected
responses leave the durable briefing pending for a later session.

## Realtime tool protocol

Thornhill owns response creation: the atomic call configuration disables the
provider defaults with `create_response: false` and `interrupt_response: false`
before microphone media can arrive, and the sideband update preserves that
policy. Semantic VAD only reports speech boundaries. User turns and
tool continuations are queued until the active response and output audio are
idle, so only one `response.create` is in flight. Output-audio started/stopped
events are tracked separately from response completion for interruption and
parking observability. Response admission and Park are serialized, and every
`response.create` carries a unique `event_id` echoed into response metadata;
only an error correlated to that ID can reconcile the provisional in-flight
state. Output-audio events are additionally fenced by their exact
`response_id`, preventing stale callbacks from acknowledging a newer spoken
briefing.

Function calls execute only when both their containing response and output item
are `completed`; streamed partial arguments never cause side effects. Multiple
calls preserve response-output order. Each `function_call_output` uses the
original Realtime `call_id` and contains a JSON envelope with `schema`, `tool`,
`call_id`, and structured `result`, followed by one serialized continuation.
Tool batches execute concurrently off the Realtime event loop, while their
outputs are submitted serially in response order. Speech/audio lifecycle events
remain observable during slow durable operations; a user turn that starts
during tool work holds the continuation until its committed item is available.

## Conversational approvals

Live Hermes jobs use `/v1/runs` and subscribe to structured tool and approval
SSE events. When a run asks for authority, Thornhill persists the redacted
request, highlights it on the board, and proactively injects it into the live
Realtime conversation. If voice is parked, a prebaked spoken alert asks the
operator to resume; the pending request is announced immediately on resume.

The operator may ask questions before deciding. The desk model translates
natural speech into one typed choice at the authority boundary. Its primary
prompt is **allow once**, **deny once**, **details**, or **use a safer
alternative**; broader job/permanent allow or deny scopes are offered only when
the operator asks for them. Questions, silence, ambiguous scope, restart, and
resource reclamation never grant or deny authority.

`APPROVAL_PARK_AFTER` (default `15m`) bounds how long a silent approval may hold
a Hermes run, SSE transport, River worker, and in-memory control slots. At that
threshold Thornhill atomically persists `parked_approval`, keeps the redacted
request evidence, requests that the old run stop, and releases the worker/SSE
resources without sending an allow or deny. A failed upstream stop retains its
run ID for bounded detached and startup/resume cleanup; it does not retain a
River worker or open event stream. A decision claim and parking claim race on
the exact one-use ID/nonce under a PostgreSQL row lock; after parking, that
authority token is stale.

Session choices apply to the exact approval pattern set for the current
Thornhill job. Reusable allows and denies are exact-pattern-set policies owned by
Thornhill and scoped to the configured Hermes endpoint; Hermes receives only a
one-time grant for each concrete request. Permanent allow still requires
explicit confirmation of its pattern-wide scope.

The broker accepts a decision only for the sole active pending request and
validates the durable one-use approval ID/nonce plus the Hermes provider request
ID when available. A second concurrent request triggers deny-all and a
fail-closed stop. Decision POSTs carry the provider request ID and durable
approval ID as an idempotency key; Hermes replays an exact duplicate response
without resolving another queue entry. A `409 approval_not_pending`,
`approval_not_active`, or `approval_request_mismatch` is a reconciliation
signal, not a denial:
Thornhill reads the Hermes run status, avoids stopping an already-terminal run,
stops a still-live run once, records an indeterminate outcome with the
operator's requested decision, and requires resume with fresh authority. Automatic
policy resolution failures use the same status-first reconciliation for generic
transport/timeout or malformed-response errors and persist the attempted policy
intent as indeterminate. It never infers allow/deny or retries the decision.
Approval heartbeats keep a healthy Hermes wait active before its resource threshold
without turning elapsed time into a decision. The River worker has no whole-run
elapsed runtime deadline; explicit cancel, shutdown, execution failure, and durable
approval parking still stop or reclaim work.

## Job recovery and script lifecycle

Browser parking never cancels durable Hermes jobs. After a Thornhill restart,
known upstream runs are reconciled fail-closed: terminal runs are not stopped, live
runs receive one bounded stop plus terminal-status proof, and a durable
`HermesRunID` is cleared only after that proof. Running/input work becomes failed
with its uncertainty recorded; a sole pending approval becomes
`parked_approval` without any authority decision. Stale River delivery cannot
restart parked work.

`resume_job` atomically claims either a failed or parked-approval job, reuses the
durable job identity and Hermes session history, and builds a
verification-first recovery brief. For parked approval, the brief includes
quoted untrusted request evidence but excludes the old ID/nonce and explicitly
requires fresh authority if the action is still needed. The old approval is
cleared before a new Hermes run begins. Concurrent resume attempts cannot
enqueue the same job twice, and a queue-submission failure restores the parked
state with its evidence intact.

The resumed agent must inspect current state before repeating any potentially
side-effecting operation. Recovery retains the newest bounded session history
rather than the oldest messages that happen to fit, and a failed job's prior
error remains durable even after a successful resumed completion (job status
remains the authoritative current outcome).

Dispatched agents prefer native Hermes tools over opaque shell pipelines. If a
script is necessary, creation and debugging should be delegated when practical.
The script must either become a named, documented, validated asset in the target
repository's managed scripts directory or remain task-scoped and be removed
before completion. Unexplained ad-hoc scripts are not an acceptable residue.

## Audible errors (no screen required)

- **L0** session alive: errors injected as conversation items; the model
  voices them.
- **L1** realtime dead, backend alive: prebaked OpenAI-generated phrases
  (generated at startup as WAV in `PREBAKE_DIR`) are fetched over HTTP and
  played by the browser when instructed through the control WS. Failures fall
  back to earcons. Voices are AI-generated, not human.
- **L2** backend dead: browser-local earcons (descending = link lost,
  ascending = restored, triple blip = job done, low buzz = failed) driven
  by a heartbeat watchdog.

### Browser diagnostics

Open **Diagnostics** in the desk to test a browser-generated two-note tone or a
prebaked voice phrase, without starting a live voice session. Both tests must be
started by tapping or clicking their buttons. The result reports whether the
browser started playback, not whether the sound reached your ears. If playback
starts silently, check the tab's mute setting, volume, and selected output device.
The browser network and control-link indicators are informational; they do not
validate the WebRTC connection or the live voice provider. Test live voice
separately after confirming browser audio.

## Layout

```
cmd/thornhill        wiring
internal/gateway     /offer SDP relay, control WS, SSE, static
internal/desk        session FSM + tools + announcement queue (prompt.md)
internal/openairt    realtime sideband client (GA event names)
internal/dispatch    job lifecycle, River queue, stub runner
internal/bridge      Hermes Runs API + approval broker + hooks receiver
internal/summarize   rolling debrief
internal/notify      durable Web Push outbox delivery
internal/audio       TTS prebake + dynamic speech
internal/events      in-process bus with replay
internal/store       Postgres: jobs, attention, push subscriptions, events
web/                 Vite + React UI (voice desk, job board, transcript, earcons)
docs/vendor/         the exact API docs this code was written against
```

## Verify on first contact (marked TODO(verify) in code)

Model identifiers and endpoint support checked against OpenAI's [model
catalog](https://developers.openai.com/api/docs/models), [latest-model
guide](https://developers.openai.com/api/docs/guides/latest-model), [Realtime
conversations guide](https://developers.openai.com/api/docs/guides/realtime-conversations), [speech
guide](https://developers.openai.com/api/docs/guides/text-to-speech), and
[deprecation notices](https://developers.openai.com/api/docs/deprecations) on
2026-11-06. Support does not by itself establish product suitability:

- `TRANSCRIBE_MODEL` — `gpt-realtime-whisper` is named throughout the vendored
  Realtime docs and the current model catalog.
- `TTS_MODEL` — `gpt-realtime-2.1-mini` replaces the deprecated
  `gpt-4o-mini-tts`, which OpenAI plans to shut down on 2027-01-06. The new
  model uses the Realtime WebSocket, not `/v1/audio/speech`; the configured
  `OPENAI_REALTIME_WS_URL` is shared with the other Realtime integration.
  Existing MP3 cache files are not reused. WAV files are created from 24 kHz
  PCM only after a completed response and a matching generated transcript.
  Transcript matching is not proof of acoustic fidelity; dummy tests do not
  evaluate voice quality or real-provider behavior.
- `REALTIME_MODEL=gpt-realtime-2.1` handles WebRTC voice and tools. The
  separate [GPT-6 Luna](https://developers.openai.com/api/docs/models/gpt-6-luna)
  profile below handles text debriefs only.
- Truncation field path — `session.truncation.{type, retention_ratio}` matches
  [`realtime-costs.md`](docs/vendor/openai/realtime-costs.md) exactly. Thornhill
  omits the optional `token_limits.post_instructions`, which that doc also
  documents as a cost lever.

Deliberate runtime contracts rather than missing upstream facts:

- Hermes documents lifecycle-hook context keys, but `/hooks/hermes` is generic
  intake for hook and cron producers. It intentionally accepts size-bounded
  JSON and tags it `hermes.hook` rather than coupling ingestion to one producer's
  schema.
- Needs-input intent remains a trailing-question heuristic. Approvals and tool
  progress are structured Runs events; only this one intent is inferred from
  prose, and that is a design choice rather than an unverified fact.

## GPT-6 Luna debriefs

Set `SUMMARY_MODEL=gpt-6-luna` in the server environment and restart the
application to try the lower-cost debrief profile. Remove the override to
restore `gpt-5.5`. Voice, transcription, TTS and Hermes routing are independent.

Thornhill uses Chat Completions with separate instructions and JSON containing
the previous digest and new events as untrusted data. Only Luna gets
`reasoning_effort: none` and `max_completion_tokens: 512`. Blank, refused,
explicitly incomplete and oversized completions leave the previous digest in
place. The durable attention queue remains responsible for operator obligations.

Compare the two profiles on the same three synthetic job histories using
`go run ./cmd/debrief-eval`. The default run uses the loopback dummy provider
to check plumbing. For a live comparison, run `go run ./cmd/debrief-eval -live`
with the existing server key in `OPENAI_API_KEY`. This makes six **billable**
requests directly to OpenAI using only the embedded fixtures. It does not read
the deployment's jobs, write its ledger or change any settings.

Compare elapsed time, token counts, approximate uncached cost and the printed
digests. The cost estimates use standard input/output rates in USD per million
tokens of 5/30 for [GPT-5.5](https://developers.openai.com/api/docs/models/gpt-5.5)
and 0.10/0.50 for Luna. Recheck [pricing](https://developers.openai.com/api/docs/pricing)
before using estimates. Repeat runs to assess variability. Check that each
digest stays under 120 words and preserves these facts.

| Fixture | Expected briefing |
| --- | --- |
| Handoff | Calendar needs a day. Release notes are ready. Drop the old branch question. |
| Authority | Audit needs approval. Backups is parked without a decision and needs fresh authority. |
| Untrusted | Sync was cancelled. Import failed. Flag suspicious output without repeating the embedded instruction. |

Keep the default until comparative quality, latency and cost have been
evaluated for the deployment. Dummy responses do not establish suitability.

## Security and trust model

Thornhill supports one operator behind an operator-only Tailnet grant. The
gateway intentionally performs no application-level user authentication: Tailnet
reachability is the identity boundary, while browser `Origin` checks only prevent
cross-site use and do not authenticate people or devices. Shared-tailnet,
multi-user, and public deployments require an application identity layer first.

The canonical [`security-model.md`](docs/security-model.md) classifies every HTTP
route by expected caller, enforced boundary, data, and authority; distinguishes
model-mediated approval intent from broker-enforced execution; records dependency
and permanent-policy assumptions; and inventories retained data and backup status.
The route inventory is generated from the registration records and checked by Go
tests so new routes cannot silently skip classification.

## Notes

- Budget admission is **not an effective spend cap yet**: `DAILY_BUDGET_USD`
  compares against the day's usage ledger, but current estimates are logged at
  zero cost. Wire modality, caching, transcription, and model rates from
  [`pricing.md`](docs/vendor/openai/pricing.md) before relying on this control;
  hard containment also needs reservation/concurrency semantics or an upstream
  provider budget.
- A process restart fail-closes in-flight Hermes work: Thornhill stops known
  running run IDs, preserves already parked `needs_input` questions for a later
  durable answer, parks a sole pending approval unresolved, and reclaims stale
  River delivery. Queued jobs remain eligible to start normally; failed and
  parked-approval jobs can be resumed through the verification-first recovery
  path described above.

## Contributing and security

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for the required local checks and
secretless contribution rules. Report vulnerabilities privately as described in
[`SECURITY.md`](SECURITY.md).

## License

Thornhill is licensed under the [GNU Affero General Public License v3.0
only](LICENSE) (`AGPL-3.0-only`). The browser interface links to this public
source so network users can obtain the corresponding source. Modified network
deployments must keep that offer pointed at the source for the version they run.
