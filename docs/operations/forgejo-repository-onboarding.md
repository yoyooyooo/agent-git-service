# Initializing an AGS repository with Forgejo

Official `gh repo create` creates the native AGS repository. It does not create
the Forgejo repository, select a CI backend, install its policy, or prove a
projection works. For deployments requiring Forgejo, repository creation is
incomplete until its mapping, provider policy, initial base and CI binding are
verified. A native human site administrator can complete those initialization
steps remotely with `agsx onboarding plan|apply|status` on an enabled deployment.

`forgejo-authority` is the service's host-local operator tool. Its new
`onboard-*` and `seed-*` modes each require exactly one explicit AGS repository
mapping. They do not read another client's configuration, create provider
credentials, change Git origins, edit the integrations file, restart AGS, or
merge a PR. Ordinary clients continue to use official Git and gh.

## Remote initialization

The service exposes the administrator extension below. Official `gh repo create`
still owns native creation. AGSX uses the selected AGS host's official gh
authentication; it never reads a Forgejo token, opens SSH, or edits a host file.

| Method and path | Contract |
| --- | --- |
| `GET /api/ext/v1/repos/{owner}/{repo}/onboarding` | Read configured and loaded policy, provider readiness and exact initial base evidence. |
| `POST /api/ext/v1/repos/{owner}/{repo}/onboarding/plan` | Read a proposed initialization without writing the provider or configuration. |
| `POST /api/ext/v1/repos/{owner}/{repo}/onboarding/apply` | Compare the reviewed fingerprint, perform missing steps once, persist and activate both repository policies, and read back. |

The JSON policy fields are `forgejo_repository`, `merge_method`,
`fast_forward_ack`, `ci_backend`, and `required_checks`; apply also requires
`expected_plan`. The repository path identifies an existing native repository.
The service derives its current owner/ID, default branch, visibility, bare path
and full base SHA. No request accepts an arbitrary source path, URL or credential.

New repositories need an explicit merge method (`fast-forward-only`, `rebase`,
or `squash`) and required-check policy. `required_checks: []` is an intentional
empty policy; omission/null means unknown. The default provider destination and
CI backend come from the server. The CI backend must belong to the same Forgejo
origin. An existing mapping can have missing policy filled in; onboarding cannot
retarget it or replace an established merge/CI policy. It is an initializer,
not a general online policy editor.

Enable remote initialization in the owner-only integrations file through the
deployment's normal restart procedure:

```yaml
forgejo:
  enabled: true
  explicit_repositories_only: true
  repository_onboarding_enabled: true
  # Existing base_url, projection credential, private_repos and default_owner.
  authority_policy:
    enabled: true
    integration_bot: ags-bot
    webhook_url: https://ags.example.test/api/v3/integrations/forgejo/webhook
    operator_token_file: /etc/ags/private/forgejo-operator.token
```

The deployment must also configure the webhook secret, trusted CI backend and an
enabled `projection_drift` alert target. The file must be a regular, non-symlink
file owned by the service user with no group/other access. The selected file owns
the Forgejo section; legacy environment and JSON mapping overrides cannot replace
the policies written by this API after a restart. Provider administrative and
projection credentials stay separate server capabilities.

`explicit_repositories_only` opts out of legacy implicit owner/name mapping.
Unlisted repositories perform no Forgejo push or PR projection. When global PR
projection is enabled, an unlisted repository's merge fails closed until an
explicit policy exists. Deleting an obsolete mapping therefore retires its
projection without a permanent disabled tombstone. Deployments without the flag
retain their existing default mapping behavior.

Every request rechecks the actual native user and repository permission. A
repository administrator who is not a site administrator, a delegated session,
an agent principal, an anonymous caller, and a foreign tenant/DB context cannot
use this capability. Provider writes and configuration commit recheck the native
authority, repository identity and source SHA.

Apply serializes writes with an owner-only file lock across AGS processes and
compares the fresh plan with `expected_plan` before
provider effects. It atomically replaces the existing YAML and publishes one
immutable runtime snapshot containing both Forgejo mappings and CI bindings.
These two repository sections take effect immediately; no restart follows an
API apply. Other settings remain deployment-owned. Independent file edits cause
a conflict instead of being overwritten; reload the service through the normal
configuration workflow before retrying. Stop the service for manual file edits;
an editor that ignores the lock is not a supported concurrent writer. A repeated converged apply leaves the
file and provider unchanged.

Responses use `schema: "ags.repository-onboarding.v1"` and report `configured`,
`loaded`, `provider_ready`, `seeded`, and `ready` separately. `ready` confirms
initialization only. `remaining_steps` continues to require a real current-head
PR/CI acceptance. Partial failures retain observed stages and never claim that
unverified steps succeeded. Unknown create/push responses are read back without
repeating the write. If the outer apply response is lost, read status and a fresh
plan before another deliberate apply. A 409 means the plan/configuration changed;
503 means a prerequisite or provider observation is unavailable. Responses do
not contain credentials or local bare-repository paths.

## Host-local alternative: prepare the server policy

Use the deployment's existing reviewed configuration workflow. Record the AGS
repository identity, visibility, current default branch and complete source SHA.
Add an explicit `forgejo.repos` mapping with a `delegated_merge_method`. A missing
merge-authority choice cannot be treated as an approved native-only fallback.

For example, a private deployment selecting Forgejo Actions needs policies like
the following. Existing server credentials, webhook/alert settings and trusted
provider URLs remain deployment-owned.

```yaml
forgejo:
  private_repos: true
  repos:
    source/widget:
      owner: mirror
      repo: widget
      base_branch: main
      delegated_merge_method: fast-forward-only
      auto_pr: true
ci:
  backends:
    provider-ci:
      kind: forgejo
      url: https://forgejo.example.test
      token_file: /etc/ags/private/forgejo-ci.token
  repositories:
    source/widget:
      backend: provider-ci
      repository: mirror/widget
      required_checks: [offline-tests]
```

Do not insert a required check until its real workflow producer is defined.
An explicit empty check list is a policy choice, not evidence of a passing run.
The CI and projection destinations must be checked separately when they differ.

Build the operator from reviewed service source using the repository's Go
toolchain. A build does not install or restart a running service:

```sh
go build -o /operator-owned/bin/forgejo-authority ./cmd/forgejo-authority
```

## Create and verify the provider repository

The candidate integrations file must already contain the exact mapping, an
enabled authority policy and projection-drift alert destination. It may be a
reviewed candidate before activation; command success does not attest that the
running AGS loaded that file.

```sh
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode onboard-plan
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode onboard-apply -expected-plan '<fingerprint>'
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode onboard-verify
```

Copy the fingerprint from the reviewed plan, not a credential hash. It covers
only non-secret destination/policy and observed repository/authority facts.
Apply reads a fresh plan and refuses changes to that plan before mutations.

The tool creates a missing empty repository with the configured visibility and
base branch. An operator creating under another existing user needs a verified
provider administrator; no user account is created. Existing visibility/default
branch conflicts are blockers and are never silently rewritten. An empty
repository may not yet report a default branch; that remains explicit as
`default_branch_verified: false` until the seed readback.

It reads the configured integration bot's actual repository permission even
when the operator is an administrator, then reuses the authority policy for its
write grant, labels, signed webhook and base protection. If CI explicitly selects
the same Forgejo origin/repository, it also verifies and enables `has_actions`.
Unknown Actions policy blocks that step instead of becoming success. This does
not prove any CI job ran.

An unknown create response gets one exact repository readback, never another
POST. Errors retain completed stages. Inspect a fresh plan before resuming;
the command does not roll back an already-created repository or erase evidence.
Reapplying a fresh converged plan makes no provider mutations.
Existing restrictive push or merge whitelists are preserved. A restriction that
already admits the configured bot can be verified without rewriting it; one
that excludes the bot requires operator review. The command also
records `fast_forward_ack`, but enabling that optional acknowledgement remains an
explicit repository merge-policy decision, not a side effect of onboarding.

## Seed only the initial default branch

Use the actual AGS bare repository and the full current source base SHA. The
operator uses the existing projection credential for this phase, separately from
the administrative bootstrap credential. It never prints either credential.
`seed-plan` reads that credential's real provider user and requires its login to
match the configured integration bot. Its non-secret account ID/login participates
in the plan. Seed modes reject `-operator-token-file` rather than silently using
or ignoring an administrative override.

```sh
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode seed-plan \
  -source-repo /srv/ags/repos/source/widget.git -source-sha '<full-source-sha>'
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode seed-apply \
  -source-repo /srv/ags/repos/source/widget.git -source-sha '<full-source-sha>' \
  -expected-plan '<seed-fingerprint>'
forgejo-authority -config /operator-owned/integrations.yaml \
  -repo source/widget -mode seed-verify \
  -source-repo /srv/ags/repos/source/widget.git -source-sha '<full-source-sha>'
```

The source must be bare, its configured base must resolve to the requested
commit, and the exact provider repository identity/visibility must match.
Only an empty provider with a missing base ref permits a write. The push names
the immutable source SHA and requires the destination ref still to be absent;
a concurrent creation fails the lease even if a fast-forward would be possible.
An already-equal SHA is a no-op. Any different existing SHA is blocked.

This operation writes no AGS ref, tag or unrelated provider branch. It is not a
general ref-convergence/repair facility. The result is independently read back;
an uncertain push is never automatically replayed. Source movement requires a
new inspection, not rewriting a provider ref to make the verification green.

## Finish the complete acceptance

For the host-local alternative, activate the reviewed mapping and CI policy
through the deployment's normal restart procedure and read back readiness. The
remote API already persists and activates those two sections and reports
`configured`/`loaded`; it does not hot-reload unrelated settings. Keep the
previous configuration as the deployment's rollback point until acceptance
completes.

Create a real branch and PR with official Git and gh. Verify the AGS PR's saved
Forgejo association, both exact head SHAs, the current-head required CI jobs and
the configured merge/review gates. Empty checks are not green. The onboarding
JSON retains these as `remaining_steps`; `provider_ready` describes only provider
bootstrap, not end-to-end repository readiness. Preserve historical failed PR
projections as historical facts instead of inventing external associations.
