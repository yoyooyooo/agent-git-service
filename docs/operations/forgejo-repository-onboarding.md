# Initializing an AGS repository with Forgejo

Official `gh repo create` creates the native AGS repository. It does not create
the Forgejo repository, select a CI backend, install its policy, or prove a
projection works. For deployments requiring Forgejo, repository creation is
incomplete until the operator finishes the sequence below.

`forgejo-authority` is the service's host-local operator tool. Its new
`onboard-*` and `seed-*` modes each require exactly one explicit AGS repository
mapping. They do not read another client's configuration, create provider
credentials, change Git origins, edit the integrations file, restart AGS, or
merge a PR. Ordinary clients continue to use official Git and gh.

AGSX currently has no remote repository-onboarding command. The server does not
yet expose a corresponding native administrator extension. Do not replace that
missing API with a client SSH/token fallback or report that an AGSX setup command
provisions repositories.

## Prepare the server policy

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
Existing restrictive push or merge whitelists require operator review; this
bootstrap command does not clear them to obtain a green result. The plan also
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

Activate the reviewed mapping and CI policy through the deployment's normal
restart procedure, then read back its loaded configuration/readiness. No hot
reload is claimed. Keep the previous configuration as the deployment's rollback
point until acceptance completes.

Create a real branch and PR with official Git and gh. Verify the AGS PR's saved
Forgejo association, both exact head SHAs, the current-head required CI jobs and
the configured merge/review gates. Empty checks are not green. The onboarding
JSON retains these as `remaining_steps`; `provider_ready` describes only provider
bootstrap, not end-to-end repository readiness. Preserve historical failed PR
projections as historical facts instead of inventing external associations.
