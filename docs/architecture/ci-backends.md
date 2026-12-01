# Independently selected CI backends

Git hosting, PR projection, CI execution and merge authority are separate concerns.
The default CI backend remains native AGS Actions; Forgejo is not an implicit
default. A repository may explicitly select `none` or a named backend. Selecting
CI never changes the repository's Git store, credentials, provider PR binding or
configured merge authority.

## Configuration

In the existing integrations file:

```yaml
ci:
  default_backend: native
  backends:
    build-farm:
      kind: forgejo
      url: https://forgejo.example.test
      # Optional trusted browser URL; never an API or credential destination.
      web_url: https://build.example.test
      token_file: private/ci-forgejo.token
      task_page_limit: 100
      log_bridge:
        url: https://logs.example.test
        token_file: private/ci-logs.token
    hosted-actions:
      kind: github-actions
      url: https://api.github.com
      token_file: private/ci-github.token
      # Exact hosts only, needed only when a log endpoint returns a signed URL.
      log_download_hosts: []
  repositories:
    team/service:
      backend: build-farm
      repository: ci/service
      required_checks: [unit, lint]
    team/another:
      backend: hosted-actions
      repository: ci/another
      required_checks: []
    team/documentation:
      backend: none
```

Token paths resolve relative to the integrations file. They must be bounded,
owner-only regular files. Ordinary AGS user credentials never leave AGS for a CI
provider or log bridge. HTTP requires explicit `allow_http: true`; production
should use verified TLS. CI fields are strictly decoded: a misspelled selector
cannot silently revert to another backend.

`web_url` is a Forgejo browser alias for read locators; it does not change the API
destination or any existing CI resource ID. If omitted, a Forgejo CI backend at
the same API origin as the configured Forgejo integration may inherit that
integration's validated `web_base_url`. An explicit CI `web_url` takes precedence;
an unrelated provider never inherits the alias.

`required_checks: []` is a known empty set; omission is unknown for an external
backend. Current AGS branch protection requirements are unioned with configured
requirements and cannot be removed by changing CI backend. Unknown policy cannot
be reported as known-green `isRequired` evidence. `none` does not erase an already
configured branch protection requirement.

## Contract and implementations

`internal/cibackend` owns bounded Runs/Run/Jobs/Job/Logs/Workflows/Action contracts,
not Git storage or native AGS permissions. The service resolves a repository's
current backend once, authorizes access to the AGS repository, and translates its
observations to standard Actions routes and GraphQL checks.

GitHub Actions and Forgejo have distinct adapters. GitHub uses its published
workflow/run/job REST forms. Forgejo uses actual ActionRun and ActionTask shapes:
run ID, repository run number and task/job ID are distinct. It does not pretend
that `/actions/jobs` exists on a Forgejo API that does not provide it.

Some Forgejo versions expose the run collection without `GET actions/runs/{id}`.
On a 404/405/501 from that read, AGS locates the exact provider database ID in
bounded collection pages (the same `task_page_limit` budget). Repository run
numbers are never used as database IDs. Duplicate IDs, changed totals, incomplete
inventories and an exhausted budget return unavailable; authentication failures,
transport failures and other provider errors do not trigger this fallback.
Details, jobs and logs all use this lookup, so a successful `gh run list` does not
lead to a false missing-run error solely because the single-run route is absent.

### Forgejo read locators

The GET run detail, jobs and logs routes (including attempt routes) also accept
`forgejo:<repository-run-number>` or an encoded Forgejo browser run URL. This is
an explicit AGS compatibility extension for stock `gh run view`. The service
authorizes the AGS repository first, then the adapter queries the configured
provider's public `run_number` filter and requires one exact result. Responses
always contain the existing canonical AGS numeric ID; subsequent client requests
use that ID normally.

A URL must match the selected backend's configured API/browser base and exact
external repository. It must have no credentials, query or fragment. The URL is
parsed as a locator and is never fetched. A bare numeric value remains an AGS
resource ID, so it cannot accidentally select a same-numbered provider run.
Mutation routes continue to require canonical numeric IDs.

```bash
gh run view forgejo:9 -R team/service --json databaseId,number,headSha,jobs
gh run view https://build.example.test/ci/service/actions/runs/9 \
  -R team/service --log-failed
```

### Run filtering and pagination

Forgejo run responses expose the real source branch as `head_branch`. For a PR
run, the service resolves the provider's `#<number>` ref through the native PR
projection, scoped to the AGS repository, selected provider origin and base
path, external repository and exact provider PR number. `pull_requests` contains
the associated AGS PR identity and AGS API URL; provider PR numbers never become
native PR numbers. `ags_ci_provider_ref` retains the original provider ref for
diagnosis and exact log/check binding. Run IDs and `head_sha` do not change.
`exclude_pull_requests=true` omits the association list without changing branch
normalization, for both list and detail reads.

Closed PRs and runs before a force push retain their exact projection association.
An association's `head.sha` is that run's commit, not the PR's new head. The API
does not invent a historical base commit. Missing mappings, foreign origins,
different provider base paths and inconsistent source branches leave PR-run
`head_branch` null and `pull_requests` empty; database failures remain errors.
A PR event whose only ref is a commit SHA has no exact PR locator and stays
unattributed. Shared SHAs and branch names never supply a guessed PR association.
A real push branch named `#42` remains that literal branch and does not acquire
PR #42's identity. These display associations do not grant merge authority.

The public `branch` filter accepts the real source branch. The service expands
it to that branch and the exact provider refs from all of its verified PR
projections, including closed PRs. It uses the existing single-ref backend
queries, so no new log-bridge protocol is required. Runs are classified by event
and resolved branch before counting, sorting and slicing the requested page.
This separates a literal `#42` branch from the provider PR ref with the same
display text, and keeps `total_count` and continuation links accurate.
Expanded observation has a 20-second deadline and a total budget of 100 backend
pages of at most 100 rows each. Too many projections, changed inventories,
duplicate identities or an exhausted budget return an error, never a partial
page or a false zero count. Projection lookups are cached only within that
request. Ordinary branches without PR projections keep the indexed single-page
path. The legacy public-API fallback still has its own bounded inventory cost
described below; exact commit filters reduce that work.

Commit `check-runs` responses paginate the completed check inventory for both
native and selected external CI. `total_count` remains the full count on every
page; `check_runs` contains only that page and is `[]` beyond the last page.
Stable IDs determine ordering before slicing, including checks collected from
independent workflows. Continuation links use the configured AGS API origin so
official `gh api --paginate` follows the same backend. Page and size validation
matches Actions runs (`page=1..1000`, `per_page=1..100`).

Forgejo listings are ordered by repository run number descending. Branch,
workflow, head SHA, event and status/conclusion filters apply before the client
page is selected. `status=failure` matches the conclusion of a completed run;
`status=completed` matches its execution state. `total_count` counts the filtered
inventory and pages may contain up to 100 runs even when Forgejo's public API
caps each provider page at 50. The returned next link preserves the filters.

An upgraded explicit bridge exposes the repository-bound read-only
`GET /api/internal/provider-logs/repos/{owner}/{repo}/runs` resource with schema
`ags.internal-provider-runs.v1`. It counts and selects an ordered page in one
read-only repeatable-read transaction. It never returns event payloads or
credentials. The adapter validates the response repository, query match, order,
page size and run identities before mapping them.

When an older bridge returns 404/501, AGS reads the public run collection within
the configured `task_page_limit` budget and request deadline. Supported head,
event and status filters reduce provider work; the complete remaining inventory
is validated, sorted and filtered before pagination. Duplicate IDs or run
numbers, changing totals, incomplete pages and exhausted budgets fail explicitly.
The first provider page establishes the bounded inventory size. Up to four
workers then fetch the remaining pages concurrently with separate query values;
any error cancels the other reads, and every worker finishes before a result is
returned. Completion order does not change page-size or identity validation.
Provider denial, outage or malformed indexed evidence does not trigger fallback.
The default budget is 100 provider pages (5,000 runs); select an exact head to
reduce work or upgrade the bridge for larger inventories. The separate legacy
single-run lookup still reads raw provider pages and may stop at an exact match;
it does not repeat the full listing scan for each page.

For repositories with large histories, deploy and verify the indexed bridge
before upgrading the client-facing adapter. The public API includes complete
event payloads and repository objects in every run; even an inventory below the
page budget can exceed the request deadline while those bodies are transferred.
Bounded concurrency reduces request latency but cannot remove that transfer
cost. A missing indexed endpoint therefore provides protocol compatibility,
not a guarantee that broad listings will finish in time. Verify an unfiltered
100-item read and subsequent page against the actual repository during rollout;
keep the previous client-facing version if this check fails.

Missing capabilities return unsupported. Forgejo cancel and workflow catalogue
management remain unsupported. Reruns use the public workflow dispatch API as
described below; no private web endpoints, SQL or another backend are used.
For `gh run list` name lookup, an explicitly labelled catalogue of already
observed workflow identities is available, with state `unknown`; this is not a
list of enabled workflows.

Forgejo runs are selected with the public `head_sha` filter. Forgejo jobs are then
selected by exact repository run number, workflow and head, and intersected with
the current `action_run_job.task_id` associations from the explicit bridge's
`GET /api/internal/provider-logs/repos/{owner}/{repo}/runs/{run}/jobs` resource
(`ags.internal-provider-jobs.v1`). The inventory binds repository, provider run ID,
run number and commit; all job/task commits must agree. The bridge enumerates all
jobs by the verified run ID before validating each job and task repository against
the run repository. A mismatched repository fails the entire inventory with
`metadata_invalid` (502), so the adapter cannot report a complete job list or
return a partial run-log ZIP for that inventory. Historical retry tasks
without a current job association are excluded, and previously mapped orphan job
IDs return 404. Names are not deduplicated: matrix jobs may share a display name.
Positive task IDs without a matching task, changed inventories and incomplete
public task observations fail explicitly rather than dropping current jobs.

A current attempt can legitimately have no task yet. The bridge accepts an
unbound job only when its repository, run, commit and name are valid, `task_id=0`,
`started=0`, no task row is joined, and its state is one of:

- `Skipped` (`status=4`) with `stopped=0`.
- `Waiting` (`status=5`) or `Blocked` (`status=7`, including unmet `needs`) with
  `stopped=0` and a non-null, non-negative `attempt`.
- `Cancelled` (`status=3`) with non-null, non-negative `stopped` and `attempt`.
  Cancellation can stamp `stopped` before any runner claims the attempt.

[Forgejo 15 prepares the initial attempt and reruns](https://codeberg.org/forgejo/forgejo/src/tag/v15.0.12/models/actions/run_job.go)
by incrementing `attempt` before a runner claims the job. That counter alone is
not evidence of execution:
legacy zero and prepared positive counters are both valid. For waiting, blocked
and cancelled jobs, null or negative counters still reject the inventory. Started
attempts, unknown/running/failed task-less states, and inconsistent repository or
commit bindings remain errors.

Unbound jobs contribute no task or log identity. A verified empty task set skips
the repository task scan, and checks retain the provider run's queued status with
no conclusion while waiting. Historical tasks are never substituted, including
for job-log reads and run-log archives.

A mixed inventory may contain completed tasks while another job is unclaimed.
If those task checks do not express the provider run's pending, failed or
cancelled state, check aggregation also retains the existing run-level check.
It uses the mapped provider run identity and original workflow name, with no
task or job-log identity. A fully successful run adds no duplicate summary;
a task already expressing the same non-success outcome needs none either.
Real job names and results remain unchanged. A workflow and a job can share a
display name while retaining distinct identities; duplicate real job names
within one workflow remain invalid. Required policy still compares exact names
and requires every matching observation to pass, without adding requirements.

Without a configured bridge, job
inventory is unsupported (501); an older bridge lacking the resource returns 404.
The bridge and adapter therefore need compatible source versions before activation.

After the run, its repository index and the bridge inventory are verified, an
empty current-task set returns a complete empty job collection without reading
repository task history. Completeness describes the current task enumeration,
not a successful workflow: waiting or blocked runs remain queued with a null
conclusion. Missing or invalid inventories and bridge errors still fail explicitly.

For a nonempty current-task set, the public task list ignores `head_sha` and
`run_number`, so the adapter reads that list from the newest task. Forgejo 12 returns it `id DESC`, and repository run numbers increase with
those IDs, including retries of one run. After this run's tasks have been seen, the
scan stops at the first full page whose maximum run number is smaller. It does not
stop merely because the first page contained a match: a retry can place another
task of the same run on the next page.

The default work budget is 100 pages of 50 tasks, with an explicit
`task_page_limit` (1–1000) and an independent request deadline. While pages are
read, the total count must stay stable and page IDs must not overlap. Reaching the
end of the list still requires the unique observed count to match the reported
total. Stopping early because a lower run number was passed does not require
reading the older remainder, and does not report those older tasks as this run's
jobs. If neither the lower run number nor the end of the list is reached within
the budget, the response is unavailable, never an empty/successful job set. An
operator can tune observation work without changing resource identity. A repository
whose newest runs have more than the budget of newer tasks still needs a
run-specific task API or typed indexed bridge.

## Dispatching workflows with official gh

`POST /repos/{owner}/{repo}/actions/workflows/{workflow}/dispatches` forwards
an explicitly requested workflow dispatch to the selected external backend.
Repository write permission is required. A filename is accepted directly; numeric
IDs must resolve through the current repository/backend workflow identity map.
AGS resolves the requested branch, tag or commit to an immutable local source SHA
before one provider write. Missing refs return 422 and unknown/retired IDs return
404 without provider writes. A successful dispatch returns 204 and does not
create a native AGS workflow or invent a run ID. List runs at that exact SHA to
observe the provider result.

Forgejo accepts `.yml`/`.yaml` filenames and scalar inputs; boolean and numeric
inputs become strings as required by its public API. Nested inputs are rejected.
The provider validates workflow enablement and required inputs. It must expose
its public workflow dispatch API; otherwise the request remains unsupported.
An observed workflow identity is not proof that dispatch is enabled. Outages and
unknown write outcomes are errors, with no redirect following or automatic POST
replay. Read exact-head runs before deciding whether to retry.

```bash
gh workflow run ci.yml --ref "$SOURCE_REF" -f target=test
gh run list --commit "$HEAD_SHA" --json databaseId,headSha,event,status,conclusion
```

## Rerunning CI with official gh

The selected external backend supports these GitHub-shaped mutations:

- `POST /repos/{owner}/{repo}/actions/runs/{id}/rerun`
- `POST /repos/{owner}/{repo}/actions/runs/{id}/rerun-failed-jobs`
- `POST /repos/{owner}/{repo}/actions/jobs/{id}/rerun`

Successful requests return HTTP 201. Use the mapped AGS run/job ID reported by
`gh run list` or `gh run view`; unknown, foreign and retired IDs return 404.
Repository write permission is required (403). An unfinished run or a provider
state/input conflict returns 409. Provider denial remains 403; outages remain
errors. Mutations are sent once, without automatic replay or redirect following.
After an unknown result, inspect provider runs at the exact head before retrying.

GitHub Actions receives its native run, failed-jobs or job rerun request.
Forgejo 12 has no public retry route, but its public
`POST actions/workflows/{workflow}/dispatches` accepts a commit SHA. AGS dispatches
the original workflow filename with `ref` set to the original run's exact
`commit_sha`, never a moving branch. Forgejo creates a new run and job identity
with event `workflow_dispatch`; list runs again with `--commit SHA` to find it.
All three Forgejo rerun routes execute the **whole workflow**, including successful
jobs, and return `X-AGS-CI-Rerun-Scope: workflow`. Original trigger context and
custom dispatch inputs are not replayed; required inputs without defaults can
prevent dispatch. Unapproved or fork PR runs are denied rather than escalating
them to a trusted workflow dispatch.

PR checks select the newest eligible run per workflow file, regardless of event
or conclusion. Eligibility still requires the current head SHA and matching
branch or verified provider PR projection. Creation time orders runs; a higher
repository run number breaks a timestamp tie, followed by the run attempt.
A later `workflow_dispatch` can therefore replace an earlier failed PR run.
A later failed or pending run also replaces an older success. Required checks
must still all pass, including same-named checks in different workflow files.
This is AGS's evidence selection rule, not a guarantee that the provider accepts
a merge: provider branch protection and trigger-specific requirements still apply.

```bash
gh run rerun "$RUN_ID"
gh run rerun "$RUN_ID" --failed
gh run rerun --job "$JOB_ID"
gh run list --commit "$HEAD_SHA" --json databaseId,headSha,event,status,conclusion
```

Native Actions keeps its separate native execution contract; these external
adapters never fall back to native state. See [command coverage](../operations/gh-command-parity.md).

## Logs

See [Forgejo step logs](forgejo-step-logs.md) for the optional exact step layout,
unassigned-output diagnostic segment and official gh ZIP selection contract.

When Forgejo does not provide public logs, its adapter may use the explicit typed
provider-log bridge. The bridge must match repository, task ID, run number, job
name, commit, ref, event and provider PR (when applicable). It never receives an
ordinary AGS token. Push and workflow_dispatch are distinguished from actual
provider-PR runs, including when AGS PR numbers differ from provider numbers.
Forgejo stores a synchronized PR event as `pull_request_sync` while its public
Actions API reports `pull_request`. After matching the exact provider PR ref and
run/job/task commit SHAs, the bridge normalizes this known event alias in its
response. The CI adapter also normalizes `pull_request_sync` to `pull_request`
when the run has an exact provider PR identity, so standard Actions responses
and strict log receipt validation use the same event. Stored provenance is not rewritten; unknown `pull_request_*` events,
`pull_request_target`, wrong refs and wrong commits remain rejected. Upgrade the
host actually serving the log bridge as well as any affected CI adapter; updating
only the AGS client-facing primary cannot repair an older remote bridge.

Forgejo 12 may return an empty public `event` for an exact-commit workflow
dispatch while retaining `trigger_event: workflow_dispatch`. The adapter uses
that exact trigger only when the public event is empty; other missing events
remain unknown, and explicit events are preserved. A detached log or step
binding requires no provider PR, a canonical commit ref equal to the queried
head, identical stored run/job/task commits, and the raw stored
`workflow_dispatch` event. Ordinary `refs/heads/<branch>` bindings are checked
first, including branches whose names happen to be 40 hexadecimal characters.
Neither the run index nor stored provider provenance is rewritten.

Run ZIPs contain actual whole-job logs where step metadata is unavailable; no
successful steps are fabricated. If one verified job's log read fails, its
whole-job segment contains `AGS_LOG_UNAVAILABLE`, the provider job key and a safe
status category. Other jobs retain their original output; no provider error body
or partial unverified log is included. Direct job log requests retain HTTP
404/403/409/501 semantics. Inventory/binding failures before log collection,
cancellation, archive size limits and malformed archives remain errors. Signed download redirects require an exact
configured HTTPS hostname and receive no provider authorization, cookies or AGS
credentials. Only one explicit GET is allowed. Archives are checked for path
traversal, file type, entry count and total expanded bytes (8 MiB), not merely
compressed size. HTTP work is time-bounded and mutation requests are never retried.

## Reading provider logs with official gh

Use the AGS checkout's ordinary GitHub CLI configuration. For PR runs, select the
exact reviewed head and source branch, then use the returned AGS run ID. Provider
refs remain available as explicit diagnostic metadata:

```bash
HEAD_SHA="$(gh pr view "$PR" --json headRefOid --jq .headRefOid)"
HEAD_BRANCH="$(gh pr view "$PR" --json headRefName --jq .headRefName)"
gh run list --branch "$HEAD_BRANCH" --commit "$HEAD_SHA" --limit 20 \
  --json databaseId,number,headSha,status,conclusion
# RUN_ID is databaseId from the preceding AGS response, not the provider's
# display run number or global database ID. Select the intended attempt.
gh run view "$RUN_ID" --json databaseId,number,headSha,jobs
gh run view "$RUN_ID" --log-failed
gh run view "$RUN_ID" --log
# JOB_ID is a job databaseId from the same AGS run response.
gh run view --job "$JOB_ID" --log
```

No Forgejo login, provider token, alternate origin or additional PR client is
required. The server-side backend and log bridge must already be configured.
For direct REST reads, `gh api` has its own host selection. Use the authenticated
AGS API hostname explicitly when the shell's default host is GitHub:

```bash
gh api --hostname primary.example.test "repos/$REPO/actions/runs/$RUN_ID"
gh api --hostname primary.example.test "repos/$REPO/actions/runs/$RUN_ID/jobs"
gh api --hostname primary.example.test "repos/$REPO/actions/runs/$RUN_ID/logs" > logs.zip
```

A successful API read is not a successful CI result; keep the run head and
conclusion in the receipt. Missing provider step metadata may display as
`UNKNOWN STEP`; whole-job output remains the original log, not fabricated steps.

## Identity, completeness and switching

Public external run/job/workflow IDs use a stable `ci_resources` mapping above
2^52 and below 2^53, preserving exact JSON integers. Scope includes AGS repository,
backend name/kind/API origin, external repository and resource kind. Token rotation
does not change identity. Changing backend/origin/repository makes old IDs return
not-found rather than selecting a same-number object from the new provider.
The mapping is small metadata, not a log cache, and is deleted with its repository.

GraphQL checks select current PR head only and do not reuse a previous successful
attempt to hide a newer failure. Provider PR branches require a durable exact
projection with matching origin/repository/head; AGS PR numbers are never guessed
as provider PR numbers. Event classification precedes branch matching: a PR event
must satisfy the exact projection even if its `#<number>` label equals a literal
Git branch name. A push or workflow dispatch must match the actual PR head branch
and cannot borrow a provider PR label. The same job name in two workflow files is
two checks, identified by workflow file plus job name. A repeated name inside one
workflow, malformed statuses, cross-run jobs,
outages and incomplete pagination are errors, not empty success.

`HEAD /repos/...` preserves GET visibility for stock gh discovery. No-CI PRs still
return a commit connection, with empty check contexts rather than a fictitious
missing commit. Draft creation and standard merge expected-head semantics are
handled by their ordinary AGS owners, not by the CI adapter. Unset PR/check times
are JSON null, never an empty string or a fabricated year-one event.

Job-backed `GET check-runs/{id}` retains the exact repository/backend/job binding.
Structured check annotations are not currently projected by external adapters:
the optional annotations resource returns 404 with
`X-AGS-CI-Annotations: not-projected`, not a successful empty collection. Official
gh handles a missing optional annotation resource and still reports the actual
run outcome. Repository access failures and provider outages remain errors; they
are never converted to 404 for this purpose. Use the separately implemented job
logs for provider diagnostics. No synthetic file/line annotations are invented.

## Repository Actions variables

For a Forgejo-bound repository, the standard GitHub-compatible routes read the
configured Forgejo repository directly:

```text
GET /api/v3/repos/{owner}/{repo}/actions/variables
GET /api/v3/repos/{owner}/{repo}/actions/variables/{name}
```

These reads require an authenticated AGS repository administrator or owner.
AGS checks the caller's repository permission before using the provider token.
Public visibility and write permission do not grant access to variable values.
Existing delegated `review.read` and `ci.read` sessions remain denied, even if
their executor is the repository owner. A future delegated variable capability
needs an explicit grant and is not part of this implementation. Native repositories
keep their existing storage and permission checks.

Forgejo is the only source for these reads. AGS never falls back to a local
variable row. Forgejo 12's list response contains names with empty `data` fields,
so AGS reads each returned variable's detail to obtain its value. Each response
must identify the bound repository with the expected `repo_id` and `owner_id: 0`.
An observed empty string remains `""`; missing or null detail data is an error.
The GitHub response uses `name` and `value`. Forgejo does not supply variable
timestamps, so AGS omits `created_at` and `updated_at`.

List accepts a positive integer `page` and `per_page` from 1 to 100, defaulting to
1 and 30. AGS reads `/settings/api` for the provider page limit, validates
`X-Total-Count`, and combines the provider pages needed for the requested slice.
Only that slice's details are fetched, with at most four concurrent requests.
Pagination links point to AGS, allowing both `gh variable list` and
`gh api --paginate` to retrieve more than one provider page. Invalid pagination
or inconsistent provider responses fail the whole request. Variable GET responses
include `Cache-Control: no-store`; no value cache or implicit retry is used.

| Result | HTTP status | Meaning |
| --- | --- | --- |
| Observed repository definition, including an empty string | 200 | The value was read from the selected source |
| Missing AGS authentication | 401 | No authenticated caller |
| Denied delegated capability | 403 | The session does not grant variable access |
| Hidden or missing AGS repository | 404 | Existing AGS repository visibility rules apply |
| Confirmed missing Forgejo variable | 404 | The named repository definition is absent in a verified repository |
| Invalid name or pagination | 422 | The caller's request is invalid |
| Unsupported backend, operation, or scope | 501 | No local fallback or provider write is attempted |
| Provider denial, outage, timeout, invalid data, or inconsistent paging | 502 | AGS could not verify the requested values |

Provider 401/403 responses describe the server's configured credentials and
become 502, not a caller permission denial. Errors do not include provider bodies,
tokens, or variable values. Callers without the required repository permission
retain the normal AGS hidden-resource behavior.

Repository create/update/delete operations remain native-only. All environment
variable operations require a native repository backend, for both slug and numeric
repository routes. Organization variable routes have no repository binding with
which to choose a provider. They therefore require a native default and no
nonnative repository override anywhere in the registry. An unused external backend
declaration does not make the registry mixed. Mixed, external-default, and `none`
configurations return 501 for organization reads and writes. The same source guards
protect direct native service calls. Secrets are outside this variable bridge.

These endpoints report current repository definitions. They do not resolve owner,
organization, or global inheritance, and they do not describe the value captured
by an already running workflow task. A missing repository variable does not prove
a feature is disabled. A business gate must evaluate the observed value using its
own exact enablement predicate; missing values and failed reads remain unknown.

The router and service tests use isolated TiDB databases and an HTTP Forgejo
fixture, including conflicting native rows, ordinary repo owners, public readers,
and real delegated transport sessions:

```sh
go test ./internal/router ./internal/service -run '^TestActionsVariables' -count=1
```

To run the additional local official-client test, set
`AGS_VARIABLES_GH_BINARY` to an absolute path to an unmodified official `gh` binary.
It uses a temporary Unix socket and fresh client configuration; no workstation
credentials or host routing configuration are inherited. Without that variable,
only this optional local client test is skipped. The existing CI
`Official gh and CI backend acceptance` job also runs variable get/list and
`gh api --paginate` with 166 synthetic variables, a 50-item provider cap, and empty
list data, using its downloaded and checksum-verified official client.

## Verification and scope

`node scripts/gh-native-acceptance.mjs` builds this checkout and uses a hash-pinned,
unmodified official gh. It tests origin-only routing, draft/HEAD, native-no-CI,
GitHub Actions then Forgejo protocol fixtures, required checks, logs, old ID denial,
rerun dispatch and unsupported cancel, repository variable get/list/pagination,
standard merge, run identity and revocation. All resources
are disposable in a loopback-only user/network namespace. Backend fixtures use the
published API shapes; they are not evidence of running real hosted CI jobs.

This is a standard-client slice, not complete GitHub Actions API equivalence.
Forgejo 12's public REST API does not expose step or artifact collections.
When an explicit log bridge is configured, AGS also uses that authenticated,
source-CIDR-restricted bridge for read-only metadata. Steps are bound to the
same repository, task, run number, commit, ref and event as logs, but do not
require retained log files. Names, statuses and timestamps come from
`action_task_step`; the zero-based provider index becomes GitHub's one-based
`number`. Unknown status, absent times and absent conclusions remain null;
no setup/cleanup steps or successful outcomes are synthesized. Step metadata is
optional: an unavailable, denied or invalid step response is discarded and jobs
(and their check-run views) remain available with empty steps. Job list and detail
JSON include `ags_steps_status`: `available`, `missing` (a completed job with no
stored steps), `not-projected`, `unsupported`, `not-found`, `forbidden`, `conflict`,
`invalid`, `unavailable`, `timeout` or `cancelled`. This is an observation status,
not a CI outcome; official gh's standard jobs view may omit the extension, so use
`gh api` for diagnosis. This does not
relax bridge access/binding checks or mandatory job/run identity checks.

Run artifacts are bound to the exact repository, provider run ID and commit.
Following Forgejo's own artifact view, confirmed/expired rows are grouped by
artifact name, summing file sizes. AGS allocates repository/backend-scoped
artifact IDs and publishes its own `archive_download_url`. Downloads revalidate
the original parent run and artifact, never redirect credentials, and use only
an explicitly configured `FORGEJO_ACTIONS_ARTIFACT_DIR` at the bridge host.
Local v4 ZIP and legacy plain/gzip files are supported with bounded reads,
root-confined filesystem access and safe archive paths; expired, unavailable,
oversize or unconfigured storage fails explicitly. External object storage is
not supported by this bridge. No deployed database is migrated or written.

For artifact lists, a confirmed empty bridge result remains HTTP 200 with an
empty collection. Missing support (including Forgejo without `log_bridge` or a
bridge returning 501) returns 501; missing resources, denial and provider errors
remain explicit errors. Repository-wide artifact inventory is not projected and
returns 501. Run-scoped list/download remains the supported `gh run download ID`
path; a missing list cannot masquerade as “no artifacts”.
No installed bridge activation is implied by source acceptance. Commit
check-runs list the selected backend's jobs for that SHA, including a provider
branch label that is not the AGS head ref. Caches, settings and other unsupported
Actions operations still fail explicitly rather than using unrelated native state.
Provider provisioning and a production TLS/credential/log-bridge rollout are
separate explicit operations.
