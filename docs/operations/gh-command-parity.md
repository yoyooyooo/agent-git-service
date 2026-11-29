# Official gh command coverage and remaining provider gaps

Unmodified official gh is the standard client. AGS owns GitHub-shaped API
compatibility; provider-specific operator capabilities belong in AGSX. Do not
add a gh shim or a parallel PR client.

The command table describes the current server contracts. Local protocol
fixtures and the official-gh acceptance job exercise writes without production
credentials or data. Real deployments must configure the selected CI backend,
API origin and, for older Forgejo logs, the typed provider-log bridge described in
[CI backends](../architecture/ci-backends.md).

| Command | Status / scope |
| --- | --- |
| `gh repo create` + `agsx onboarding plan/apply/status` | Native creation remains in gh. On an enabled deployment, the administrator extension initializes or fills missing Forgejo mapping/CI policy, creates and seeds a missing provider, persists and activates both policies, and reads back. Real PR/CI acceptance remains explicit. |
| `gh repo view`, `gh browse --no-browser` | Supported repository discovery and configured browser origin. |
| `gh pr list`, `view`, `status`, `diff` | Supported; state filters and merged SHA are covered separately. |
| `gh pr create`, `edit`, `comment`, `ready` | Supported through native PR owners; isolated official-gh tests include durable readback. |
| `gh pr close`, `reopen` | GraphQL and REST reopen refresh the head and pull ref from the source branch, then refresh provider projections. Invalid IDs return errors rather than fabricated success. |
| `gh pr checks` | Current-head evidence from the selected backend. |
| `gh issue list`, `gh release list`, `gh label list` | Native read surfaces; an empty repository collection is valid. |
| `gh run list`, `view`, `view --exit-status` | Supported mapped run IDs; older Forgejo collection-only APIs have a bounded detail lookup. `--exit-status` preserves a failed run's exit status. |
| `gh run view --log`, `--log-failed`, `--job ID --log` | Supported with a compatible configured bridge (including current-job inventory). Missing steps show `UNKNOWN STEP`; a failed job log read leaves `AGS_LOG_UNAVAILABLE` in a run ZIP while healthy logs remain available. Direct job log failures retain their HTTP status. |
| `gh run watch --exit-status` | Official-gh tests cover pending → success and pending → failure. Optional unprojected annotations do not hide the CI result. |
| `gh api actions/runs/ID[/jobs\|/logs]` | Supported; select the AGS hostname explicitly and use AGS `databaseId`, not a provider number. |
| `gh api actions/runs/ID/attempts/1` | The exact observed Forgejo run is attempt 1; unobserved attempts are not invented. |
| `gh workflow list`, `view` | Forgejo exposes observed workflow identities with state `unknown`, not a complete enabled-workflow catalogue. Workflow path/YAML is unavailable when the provider does not expose it. |
| `gh run rerun ID`, `--failed`, `gh run rerun --job ID` | GitHub Actions forwards the native operation. Forgejo dispatches the original workflow at the exact original SHA; all variants execute the whole workflow with a new run identity and `workflow_dispatch` context. Success is 201; unknown IDs 404, write denial 403, active runs 409. See [rerun semantics](../architecture/ci-backends.md#rerunning-ci-with-official-gh). |
| `gh run cancel ID` | GitHub Actions forwards cancel; Forgejo remains 501 with no provider write. |
| `gh workflow run FILE --ref REF` | External dispatch requires native repository write permission, resolves branch/tag/commit to an immutable SHA, and forwards one provider request. Success is 204; list exact-head runs to observe it. See [dispatch semantics](../architecture/ci-backends.md#dispatching-workflows-with-official-gh). |
| `gh run delete`, `gh workflow enable/disable` | External adapter management remains explicitly unsupported. |
| `gh run download ID` | Forgejo supports run-scoped artifact lists and downloads through a configured bridge and owned artifact storage. Confirmed zero artifacts is 200; missing support is 501. Unknown or retired runs return 404. Repository-wide inventory (`gh run download` without an ID) remains 501. |

A closed mapped Forgejo PR is reopened by its exact existing number before a
metadata ensure can search open PRs; the readback must confirm the same unmerged
head/base. It cannot silently create a second provider PR. Merged terminal PRs
cannot be reopened through GraphQL or REST.

GraphQL and REST share the native PR state lifecycle. Provider convergence remains
an independent boundary: projection failure is logged after the native state
write, as on REST PATCH. A returned native OPEN state is not proof that a remote
provider has converged. Source acceptance does not deploy or restart anything.

## AGSX follow-up backlog

These are follow-ups, not implemented capabilities or permission to operate a
provider. Keep these capabilities in the companion surface.

1. **Forgejo exact-run management**: a future public retry API could preserve the
   original event and select failed jobs or one job. Current AGS reruns explicitly
   dispatch the whole original workflow at its immutable SHA. Cancel remains
   unsupported. Never replace this with private web/SQL writes, dummy commits or
   another backend; observe exact runs after an unknown write.
2. **Provider workflow catalogue/YAML and dispatch controls**: expose explicit
   provider discovery in AGSX only when official gh cannot represent the observed
   scope truthfully. An observed filename must not become a fabricated enabled
   workflow or guessed source directory. A separate explicit dispatch request follows
   the authorization and immutable-ref contract above.
3. **Provider artifacts, retention and deletion**: add provider-specific operations
   only with validated public APIs and explicit identity/authorization contracts.
   Run-scoped Forgejo reads use the bridge contract above; repository-wide inventory
   and unsupported mutations fail explicitly.
4. **Observation diagnostics**: a scoped AGSX diagnostic can explain provider
   outages, bounded inventory exhaustion, missing bridge configuration and host
   selection. It must not install an alternate gh executable or print credentials.

Use [official gh setup](official-gh.md) for routing and
[CI backends](../architecture/ci-backends.md) for identity, completeness and logs.
