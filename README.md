# Thornhill

Thornhill is a self-hosted voice desk for one operator and a fleet of
[Hermes agents](https://hermes-agent.nousresearch.com/docs). Start a job by
voice or text, answer follow-up questions, and step away while it runs.
Reopen the desk on your phone or desktop to review what happened.

[GPT-Live 1.2](https://developers.openai.com/api/docs/models/gpt-live-1.2)
handles the conversation. You can speak while it talks. It delegates reasoning
and tool requests to [GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra).
Thornhill checks requests, dispatches jobs, and records decisions in PostgreSQL.
Hermes runs the jobs with its own tools, model configuration and permissions.

```text
Browser  ◄──── WebRTC audio ────► GPT-Live 1.2 ◄────► Astra (Responses)
   │                                   │
   │ /offer + /ws                      │ Live sideband WebSocket
   ▼                                   ▼
Thornhill gateway ◄──────────────► Desk and job tools
   │                                   │
   ├── Astra debriefs                  ├── PostgreSQL and River
   └── Web Push                        └── Hermes Runs API + SSE
```

**Keep Thornhill private.** Use loopback or an operator-only Tailnet.
Anyone who can reach the desk can act as the operator. Read the
[security model](docs/security-model.md) before granting network access.

## Run it

For a fresh install, use Docker Compose and an OpenAI project API key with
access to the [configured models](#models-and-providers). Eligible ChatGPT Pro
and Business subscribers can [claim API credits](#api-credits-and-costs).

Create `.env` once. The command refuses to overwrite an existing file.

```sh
(
  set -eC
  umask 077
  password=$(openssl rand -hex 32)
  {
    printf 'THORNHILL_DB_PASSWORD=%s\n' "$password"
    grep -v '^THORNHILL_DB_PASSWORD=' .env.example
  } > .env
)
```

Set `OPENAI_API_KEY` in the private `.env` file. Keep the generated
`THORNHILL_DB_PASSWORD` stable across upgrades. It must be exactly 64 lowercase
hexadecimal characters. Leave `HERMES_BASE_URL` empty to try the desk with the
built-in stub worker.

```sh
docker compose up --build -d
```

Open [the local desk](http://127.0.0.1:8787), select **Resume voice**, and
allow microphone access. Try “Start a job called Release notes to draft a
changelog.” The stub asks a question about 45 seconds in. Answer the question,
select **Park**, then resume after another 45 seconds to review the result.
Only the worker is simulated. The voice session, delegated reasoning, summaries
and generation of missing audio clips can incur API charges.

### Connect Hermes and a phone

Set `HERMES_BASE_URL` to a trusted [Hermes Agent API server](https://hermes-agent.nousresearch.com/docs).
Configure `HERMES_API_KEY` when the server requires it. Hermes has access to
the work you send and controls the execution environment. Its credentials and
model billing are independent of Thornhill's OpenAI key.

For phone access, the microphone requires HTTPS. Keep Thornhill bound to
loopback and use Tailscale Serve on the host. If Hermes also runs on the same
Linux host at `http://127.0.0.1:8642`, set that as `HERMES_BASE_URL` in
`.env` and use the host integration override.

```sh
docker compose -f docker-compose.yml -f docker-compose.host.yml up --build -d
tailscale serve --https=8787 --bg http://127.0.0.1:8787
```

Open `https://your-host.your-tailnet.ts.net:8787` on your authorized device.
For a remote HTTPS Hermes server or the stub, use the standard Compose command
above before running Tailscale Serve.

### Upgrading an existing deployment

Keep the existing `.env`, database password and volumes. Review
[the current model settings](#models-and-providers) and any custom provider
URLs. If `.env` pins `LIVE_MODEL`, remove that override to use the new default
or set `LIVE_MODEL=gpt-live-1.2` before rebuilding.

A provider must support GPT-Live sessions, Responses delegation and
the sideband connection. A provider with only the older Realtime call
endpoint cannot run this desk.

For an existing PostgreSQL volume initialized before `THORNHILL_DB_PASSWORD`
was introduced, rotate the database role once before using `docker compose up`
directly. The following commands assume the default container name.

```sh
docker start thornhill-db-1
while IFS='=' read -r key value; do
  [ "$key" = THORNHILL_DB_PASSWORD ] && printf '%s\n' "$value"
done < .env | scripts/rotate-postgres-role-password.sh thornhill-db-1
docker compose up --build -d
```

The database entrypoint validates the password format before initializing a
fresh volume. An existing database still requires the matching password.

## Using the desk

On desktop the **Transcript** and **Job board** appear side by side. On phones
use **Voice**, **Transcript** and **Jobs** to move between sections. Starting a
new call replaces the previous voice session. Existing jobs keep running.
If the desk says **Live elsewhere**, select **Move voice here**. Once the new
session connects, the old browser releases its microphone. The desk ID on
control messages keeps late commands tied to their original call.

- **Resume voice** opens a session. **Mute** turns off microphone input while
  keeping incoming speech audible. Select **Enable audio** if your browser
  blocks playback.
- **Park** ends the voice session and frees the microphone. If the gateway
  disconnects, **Stop here** releases audio on this device. The control link
  reconnects separately.
- Type a draft at any time. Sending requires a connected control link and a live
  or quiet session. If the socket cannot send, the draft stays in the field.
  A local transcript entry records submission to the socket. Reloading clears
  unsent drafts. The tab keeps the latest 100 transcript lines. Scroll up to
  pause following and select **Latest** to catch up.
- **Attention** shows questions, pending and parked approvals, and uncertain
  outcomes. **Active** shows queued and running work. **History** shows recent
  terminal jobs. Search checks names, questions, commands and results in the
  selected view. Selecting **Attention** clears the search. The board keeps up
  to 50 terminal jobs in memory.

### Job briefings

When a job finishes, fails or needs you, Thornhill records the update in
PostgreSQL. The desk can speak a briefing and shows the updates as text.
GPT-Live provides no confirmation that your device played a particular
briefing. While the session is open, select **Mark as read** to acknowledge
the displayed batch of up to five updates. Once the server confirms receipt,
the next unread batch can appear.
Unacknowledged updates can appear again on your next call.

**Mark as read never approves a command, answers a question or changes a job.**
Review pending requests on the board and give a separate, explicit decision.
A spoken summary may omit details. Use the job record to check the command
and its scope.

### Audio and diagnostics

Select **Diagnostics** to try **Test sound** (two local tones) and **Test
speech** (a cached phrase) without opening a voice session. These checks
report playback startup. If you hear nothing, check the browser's sound
permissions, tab mute setting and selected output device. Test the live
connection separately.

All speech is AI-generated. At startup Thornhill tries to synthesize missing
alert clips into `PREBAKE_DIR`. The desk can run without these optional WAV
files. The browser uses local tones if an alert clip is unavailable. Descending
notes signal a lost link, rising notes a restored link, three blips a completed
job, and a low buzz a failed job.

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

Lock-screen notifications are generic. They cover completion, failure,
questions, approvals and parked approvals. They omit job names, prompts,
commands, errors and results. An attached voice session suppresses Web Push.
While parked or absent, the PostgreSQL outbox retries network errors, provider
`429` and `5xx` responses with bounded backoff for at most six attempts.
Connecting a call cancels an in-flight push and releases its lease. Receiving a
notification leaves the briefing unread and all approval decisions pending.

## Models and providers

| Setting | Default | Role |
| --- | --- | --- |
| `LIVE_MODEL` | `gpt-live-1.2` | Full-duplex WebRTC conversation and transcripts |
| `LIVE_VOICE` | `marin` | Spoken voice for the session |
| `REASONING_MODEL` | `gpt-6.3-astra` | Live Responses delegation and rolling debriefs |
| `HERMES_MODEL` | `default` | Passed through to Hermes, which selects its worker model |
| `TTS_MODEL` | `gpt-realtime-2.1-mini` | Synthesis of fixed alert clips only |
| `TTS_VOICE` | `alloy` | Voice for cached clips |

Remove legacy `REALTIME_MODEL`, `REALTIME_VOICE`, `TRANSCRIBE_MODEL` and
`SUMMARY_MODEL` overrides. They have no effect. If a Live session fails, the
desk reports the error and keeps the job board available. It never switches
the conversation to another model.

The server holds `OPENAI_API_KEY`. The browser posts an SDP offer to `/offer`.
The gateway creates a [Live session](https://developers.openai.com/api/docs/guides/live)
at `POST /v1/live/sessions`, returns the SDP answer and connects to
`/v1/live/sessions/{session_id}/attach` over WebSocket. Audio travels directly
between the browser and OpenAI. Browser controls and job updates use `/ws`.

`OPENAI_BASE_URL` defaults to `https://api.openai.com`. Thornhill derives both
WebSocket URLs from it. Override `OPENAI_LIVE_WS_URL` for the Live sessions
base (ending in `/v1/live/sessions`) or `OPENAI_REALTIME_WS_URL` for clip
synthesis (ending in `/v1/realtime`). Plaintext URLs are accepted only on
explicit loopback hosts.

[Responses delegation](https://developers.openai.com/api/docs/guides/live-delegation)
lets Astra request desk tools with medium reasoning effort. Thornhill waits for
a completed response before executing calls, then returns each result with its
original call ID. The same reasoning model prepares a rolling debrief
using Chat Completions with low reasoning effort and a 2,048-token cap including
reasoning. Instructions are separated from the untrusted previous digest and
new job events. Blank, refused, truncated or oversized replies leave the previous
digest intact. The durable briefing queue is independent of this summary.

## API credits and costs

Eligible paid ChatGPT Pro and Business subscribers can
[claim API credits](https://developers.openai.com/api/docs/guides/chatgpt-api-credits)
after seven paid days. The Pro 100, 200 and 500 tiers offer USD 100, 200 and
500 respectively per full billing period. The first grant is prorated and unused credit
expires at the end of the billing cycle. Check
[eligibility and availability](https://help.openai.com/en/articles/20001626)
for your account and country.

1. Open [ChatGPT billing](https://chatgpt.com/settings/billing) and select the
   API credits benefit. Link the API organization you own under the same email
   address. Check the organization carefully before confirming.
2. Verify the grant in [API Platform billing](https://platform.openai.com/settings/organization/billing/credit-grants).
3. Use a project API key from that organization in Thornhill. The grant covers
   GPT-Live, Responses, Chat Completions and Realtime synthesis. API rate limits
   still apply. Purchased credits can be used after the grant runs out.

[Sign in with ChatGPT](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)
does not authorize GPT-Live audio sessions. Codex usage through an API key is
excluded from this benefit.

[GPT-Live audio](https://developers.openai.com/api/docs/pricing#live-session-duration)
costs USD 0.05 per active minute (USD 3 per hour), billed per second. Muting the
mic or entering Thornhill's quiet state keeps the session active. OpenAI
[bills 15 seconds at setup](https://developers.openai.com/api/docs/guides/voice-latency-cost?api=live#webrtc-initialization-charges)
and applies that amount toward the call's duration. The provider's
USD 0.02/minute standby rate requires paused inference, which this desk does
not use. **Park** when you step away. Add [backend and tool costs](https://developers.openai.com/api/docs/guides/voice-latency-cost?api=live),
debriefs, clip generation and any separate Hermes provider charges.

`DAILY_BUDGET_USD` checks the current UTC day's usage ledger before admitting
a new call. It estimates Live duration at the active rate, including setup. Token
counts for delegation and summaries do not contribute to the dollar estimate.
The check admits a call on a ledger read failure and cannot stop an ongoing
call. **It is not a spending cap.** Monitor actual costs in the
[API usage dashboard](https://platform.openai.com/usage).

## Session lifecycle

The default timers move an idle session to **Standing by** after 30 seconds
and park it after 10 minutes. A muted session can park when its tab is hidden.
At 57 minutes the desk requests a rollover when idle and the browser starts a
new call. Adjust `QUIET_AFTER`, `PARK_AFTER` and `ROLLOVER_AT` in `.env`.

During **Finishing audio…** the browser stops new microphone input. The desk
waits up to 30 seconds for recent speech and pending backend or tool work,
sends `session.close` and waits up to two seconds for `session.closed`.
The browser briefly checks remote audio levels before releasing WebRTC.
Closing a call leaves durable jobs and unread briefings in place.

## Conversational approvals

Thornhill follows structured Hermes Runs events for progress and approvals.
It shows the pending command and pattern scope on the job board. If you are
parked, a cached alert can prompt you to reopen the desk.

Ask for details or a safer alternative before deciding. To decide, say or
type **allow once** or **deny once** for the relevant request. Ask for
broader scope explicitly if needed. The model interprets your intent and the
broker validates the resulting decision. Silence, questions, read receipts and
parking never grant permission.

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

Parking a call leaves durable Hermes jobs running. After a restart, Thornhill
checks known upstream runs and requests a bounded stop for any still running.
It retains unresolved run IDs until cleanup is confirmed. Interrupted running
jobs become failed, queued jobs remain eligible to start and `needs_input`
questions remain available to answer. A sole pending approval becomes
`parked_approval` without a decision. Stale River delivery cannot restart
parked work.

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

## Development

For local development, export `DATABASE_URL`, `OPENAI_API_KEY` and
`ALLOWED_ORIGINS=localhost:5173` in the gateway environment. Run `make run`
for Go on port 8787 and `make web` for Vite with hot reload. Production is
same-origin by default. Keep any development allow-list narrow.

```text
cmd/thornhill        application wiring
internal/gateway     SDP relay, control WebSocket, SSE, static assets
internal/desk        Live session, job tools, lifecycle and briefings
internal/openairt    GPT-Live sideband client
internal/dispatch    job lifecycle, River queue, stub runner
internal/bridge      Hermes Runs API, approval broker, hooks receiver
internal/summarize   rolling debrief
internal/notify      durable Web Push outbox
internal/audio       cached alert synthesis
internal/events      in-process bus with replay
internal/store       PostgreSQL jobs, attention, push subscriptions and events
web/                 Vite and React browser app
```

The local dummy provider tests the protocol without paid requests. It cannot
establish live model access, speech quality or real network timing. Test with
a short call and the stub worker before connecting a production Hermes fleet.

The `/hooks/hermes` endpoint accepts size-bounded JSON from trusted hook and
cron producers as telemetry only. A trailing question in a Hermes result can
trigger a needs-input prompt. The approval path requires structured events.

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

## Release and deployment

### Check the running revision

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

## Contributing and security

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for the required local checks and
secretless contribution rules. Report vulnerabilities privately as described in
[`SECURITY.md`](SECURITY.md).

## License

Thornhill is licensed under the [GNU Affero General Public License v3.0
only](LICENSE) (`AGPL-3.0-only`). The browser interface links to this public
source so network users can obtain the corresponding source. Modified network
deployments must keep that offer pointed at the source for the version they run.
