package rest

func repositoryOnboardingOpenAPIOperation(mode string) map[string]any {
	id := "getRepositoryOnboarding"
	summary := "Read native source, loaded mapping/CI policy, provider bootstrap, and base-ref agreement without writing. Requires a current native human site administrator; delegated sessions are rejected."
	var body map[string]any
	if mode != "status" {
		properties := map[string]any{
			"forgejo_repository": stringSchema("Explicit owner/repository under the configured Forgejo origin. Existing mapping destinations cannot be changed."),
			"merge_method":       map[string]any{"type": "string", "enum": []string{"fast-forward-only", "rebase", "squash"}, "description": "Required when the mapping has no explicit merge method. Existing explicit policy cannot be replaced."},
			"fast_forward_ack":   map[string]any{"type": "boolean", "nullable": true, "description": "Repository-local acknowledgement for fast-forward-only. Omission or null preserves current policy; initialization may fill a missing policy."},
			"ci_backend":         stringSchema("Configured same-origin Forgejo backend name. Omission preserves the binding or selects the server default; no caller-selected backend URL is accepted."),
			"required_checks":    map[string]any{"type": "array", "nullable": true, "items": map[string]any{"type": "string"}, "description": "Explicit required policy when missing. Omission or null leaves the policy unknown unless already configured. [] means no required checks; it does not attest that any workflow or CI run passed."},
		}
		var required []string
		id = "planRepositoryOnboarding"
		summary = "Read a proposed onboarding policy and its exact fingerprint without provider or configuration writes. A blocked plan may return 200; inspect blockers and changes. Requires a current native human site administrator."
		if mode == "apply" {
			id = "applyRepositoryOnboarding"
			summary = "Apply the reviewed onboarding fingerprint once, then persist and activate the paired repository mapping and CI policy. A 200 response still requires ready=true. After a lost or failed response, read status and a fresh plan; do not blindly replay the write. Requires a current native human site administrator."
			properties["expected_plan"] = map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "Exact fingerprint from a plan with the same policy."}
			required = []string{"expected_plan"}
		}
		body = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": closedObjectSchema(properties, required)}}}
	}
	return operation(id, summary, auth(), body, pathParams(param("owner", "string"), param("repo", "string")), repositoryOnboardingOpenAPIResponses())
}

func repositoryOnboardingOpenAPISchema() map[string]any {
	strings := func(description string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
	}
	checks := strings("null means the required policy is unknown; [] is an explicit empty policy, never evidence that CI passed.")
	checks["nullable"] = true
	return closedObjectSchema(map[string]any{
		"schema":        map[string]any{"type": "string", "enum": []string{"ags.repository-onboarding.v1"}},
		"repository":    stringSchema("Native owner/repository selected by the route."),
		"repository_id": map[string]any{"type": "integer", "minimum": 1},
		"base_branch":   stringSchema("Current native default branch."),
		"source_sha":    map[string]any{"type": "string", "pattern": "^([0-9a-f]{40}|[0-9a-f]{64})?$", "description": "Observed native default-branch commit; empty when no initial source commit is available."},
		"fingerprint":   map[string]any{"type": "string", "pattern": "^([0-9a-f]{64})?$", "description": "Reviewed non-secret state and policy fingerprint; empty for an incomplete blocked observation."},
		"desired": closedObjectSchema(map[string]any{
			"forgejo_repository": stringSchema("Configured or proposed Forgejo owner/repository."),
			"merge_method":       map[string]any{"type": "string", "enum": []string{"", "fast-forward-only", "rebase", "squash"}},
			"fast_forward_ack":   map[string]any{"type": "boolean"},
			"ci_backend":         stringSchema("Selected server-configured Forgejo backend."),
			"required_checks":    checks,
		}, []string{"forgejo_repository", "merge_method", "fast_forward_ack", "ci_backend", "required_checks"}),
		"configured":       map[string]any{"type": "boolean", "description": "Both native mapping and CI binding exist in the persisted snapshot; inspect changes for incomplete policy."},
		"loaded":           map[string]any{"type": "boolean", "description": "The running mapping and CI selectors consume the persisted snapshot."},
		"provider_ready":   map[string]any{"type": "boolean"},
		"seeded":           map[string]any{"type": "boolean", "description": "Provider base ref agrees with the observed native source SHA."},
		"ready":            map[string]any{"type": "boolean", "description": "Initialization converged. Real pull-request projection and CI acceptance remain separate."},
		"changes":          strings("Outstanding initialization changes. Always an array, including when empty."),
		"blockers":         strings("Reasons apply cannot proceed. Always an array, including when empty."),
		"remaining_steps":  strings("Acceptance beyond initialization, including real current-head PR projection and required checks."),
		"completed_stages": strings("Stages observed complete in this apply. Always an array, including for read requests."),
		"provider":         map[string]any{"type": "object", "description": "Optional non-secret Forgejo bootstrap observation. No provider credentials or webhook secrets are returned."},
		"seed":             map[string]any{"type": "object", "description": "Optional base-ref observation. Host-local source paths are omitted from the remote receipt."},
	}, []string{"schema", "repository", "repository_id", "base_branch", "source_sha", "fingerprint", "desired", "configured", "loaded", "provider_ready", "seeded", "ready", "changes", "blockers", "remaining_steps", "completed_stages"})
}

func repositoryOnboardingOpenAPIResponses() map[string]any {
	report := map[string]any{"$ref": "#/components/schemas/RepositoryOnboardingV1"}
	errorSchema := closedObjectSchema(map[string]any{"message": stringSchema("Bounded safe error; no raw provider diagnostics."), "code": stringSchema("Stable error classification when available."), "onboarding": report}, []string{"message"})
	content := func(schema map[string]any) map[string]any {
		return map[string]any{"application/json": map[string]any{"schema": schema}}
	}
	responses := map[string]any{"200": map[string]any{"description": "Onboarding observation. Check ready, blockers, changes, and remaining_steps.", "content": content(report)}}
	for code, description := range map[string]string{
		"400": "Invalid envelope or unknown request field", "401": "Native authentication required", "403": "Current native human site administrator and repository administration required; delegated sessions rejected", "404": "Native repository not found", "409": "Reviewed state changed, existing policy conflicts, or plan is blocked; inspect again", "415": "Requires application/json", "422": "Invalid or unsupported policy", "503": "Provider or configuration unavailable, or apply partially completed; read back before any new apply", "500": "Internal failure; inspect status before any new apply",
	} {
		responses[code] = map[string]any{"description": description, "content": content(errorSchema)}
	}
	for _, value := range responses {
		value.(map[string]any)["headers"] = map[string]any{"Cache-Control": map[string]any{"schema": map[string]any{"type": "string", "enum": []string{"no-store"}}}}
	}
	return responses
}
