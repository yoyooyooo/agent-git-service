package rest

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/rest/respond"
	"github.com/ngaut/agent-git-service/internal/service"
)

// CI dispatches one standard Actions route to the explicitly selected backend.
// Native fallback is a configuration choice, never an error-recovery strategy.
func (d *Deps) CI(native http.HandlerFunc, operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if operation == "variables" || operation == "variable" {
			w.Header().Set("Cache-Control", "no-store")
		}
		repo := d.mustGetRepo(w, r)
		if repo == nil {
			return
		}
		selected, err := d.Svc.CISelection(repo.FullName)
		if err != nil {
			ciHTTPError(w, err)
			return
		}
		if selected.Name == "native" {
			for _, param := range []string{"run_id", "job_id", "workflow_id", "check_run_id"} {
				if value := chi.URLParam(r, param); value != "" {
					n, _ := strconv.ParseUint(value, 10, 64)
					if n >= service.CIExternalIDBase {
						respond.Error(w, 404, "CI resource belongs to a different backend")
						return
					}
				}
			}
			native(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		base := d.Svc.APIBaseURL() + "/api/v3/repos/" + repo.FullName
		readID := func(param string) (uint64, bool) {
			id, e := strconv.ParseUint(chi.URLParam(r, param), 10, 64)
			if e != nil || id == 0 {
				respond.Error(w, 422, "invalid CI resource ID")
				return 0, false
			}
			return id, true
		}
		switch operation {
		case "variables":
			d.ciRepositoryVariables(w, r, repo.FullName)
			return
		case "variable":
			d.ciRepositoryVariable(w, r, repo.FullName)
			return
		case "dispatch":
			var payload struct {
				Ref    string         `json:"ref"`
				Inputs map[string]any `json:"inputs"`
			}
			if err := decodeBodyStrict(r, &payload); err != nil {
				respond.Error(w, http.StatusBadRequest, "Invalid request body")
				return
			}
			if err := d.Svc.CIDispatchWorkflow(r.Context(), repo.FullName, chi.URLParam(r, "workflow_id"), payload.Ref, payload.Inputs); err != nil {
				ciHTTPError(w, err)
				return
			}
			respond.NoContent(w)
			return
		case "check-run", "check-annotations":
			id, ok := readID("check_run_id")
			if !ok {
				return
			}
			// External check IDs are the same AGS-owned job IDs exposed to gh.
			// Resolve repository/backend/parent binding before any response; never
			// treat a foreign or retired ID as an empty successful observation.
			job, e := d.Svc.CIJob(r.Context(), repo.FullName, id)
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			if operation == "check-annotations" {
				// This adapter does not publish a structured annotation collection.
				// An absent optional resource is 404 (stock gh tolerates it), NOT
				// a fabricated successful [] or a provider/permission failure. Logs
				// remain available through their independently validated endpoint.
				w.Header().Set("X-AGS-CI-Annotations", "not-projected")
				respond.Error(w, 404, "This CI adapter does not publish structured check annotations; use job logs")
				return
			}
			respond.JSON(w, 200, ciCheckRunJSON(job, base))
			return
		case "workflows":
			q := r.URL.Query()
			page, _ := strconv.Atoi(q.Get("page"))
			size, _ := strconv.Atoi(q.Get("per_page"))
			if page == 0 {
				page = 1
			}
			if size == 0 {
				size = 30
			}
			if page < 1 || page > 1000 || size < 1 || size > 100 {
				respond.Error(w, 422, "invalid workflow pagination")
				return
			}
			result, e := d.Svc.CIWorkflows(r.Context(), repo.FullName, page, size)
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			rows := make([]any, 0, len(result.Items))
			for _, workflow := range result.Items {
				rows = append(rows, ciWorkflowJSON(workflow, base))
			}
			if !result.Complete {
				q.Set("page", strconv.Itoa(page+1))
				next := *r.URL
				next.RawQuery = q.Encode()
				w.Header().Set("Link", fmt.Sprintf("<%s%s>; rel=\"next\"", d.Svc.APIBaseURL(), next.String()))
			}
			respond.JSON(w, 200, map[string]any{"total_count": result.Total, "workflows": rows, "ags_catalog_scope": result.Scope})
			return
		case "workflow":
			item, e := d.Svc.CIWorkflow(r.Context(), repo.FullName, chi.URLParam(r, "workflow_id"))
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			respond.JSON(w, 200, ciWorkflowJSON(item, base))
			return
		case "runs":
			q := r.URL.Query()
			page, size, valid := ciRunPagination(q)
			if !valid {
				respond.Error(w, 422, "invalid CI pagination")
				return
			}
			result, e := d.Svc.CIRuns(r.Context(), repo.FullName, cibackend.Query{HeadSHA: q.Get("head_sha"), Branch: q.Get("branch"), Event: q.Get("event"), Status: q.Get("status"), Workflow: chi.URLParam(r, "workflow_id"), Page: page, PerPage: size})
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			rows := make([]any, 0, len(result.Runs))
			for _, run := range result.Runs {
				rows = append(rows, ciRunJSON(run, base, q.Get("exclude_pull_requests") == "true"))
			}
			if !result.Complete {
				q.Set("page", strconv.Itoa(page+1))
				next := *r.URL
				next.RawQuery = q.Encode()
				w.Header().Set("Link", fmt.Sprintf("<%s%s>; rel=\"next\"", d.Svc.APIBaseURL(), next.String()))
			}
			respond.JSON(w, 200, map[string]any{"total_count": result.Total, "workflow_runs": rows})
			return
		case "run", "run-jobs", "run-logs", "cancel", "rerun", "rerun-failed-jobs":
			var run service.CIRun
			var e error
			if r.Method == http.MethodGet {
				selector, err := url.PathUnescape(chi.URLParam(r, "run_id"))
				if err != nil {
					respond.Error(w, 422, "invalid CI run selector")
					return
				}
				run, e = d.Svc.CIReadRun(r.Context(), repo.FullName, selector)
			} else {
				id, ok := readID("run_id")
				if !ok {
					return
				}
				run, e = d.Svc.CIRun(r.Context(), repo.FullName, id)
			}
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			id := run.ID
			if attempt := chi.URLParam(r, "attempt_number"); attempt != "" && attempt != strconv.Itoa(run.Run.Attempt) {
				respond.Error(w, 404, "Only the selected run attempt is available")
				return
			}
			if operation == "run" {
				respond.JSON(w, 200, ciRunJSON(run, base, r.URL.Query().Get("exclude_pull_requests") == "true"))
				return
			}
			if operation == "run-jobs" {
				jobs, e := d.Svc.CIJobs(r.Context(), repo.FullName, id)
				if e != nil {
					ciHTTPError(w, e)
					return
				}
				rows := make([]any, 0, len(jobs))
				for _, j := range jobs {
					rows = append(rows, ciJobJSON(j, base))
				}
				respond.JSON(w, 200, map[string]any{"total_count": len(rows), "jobs": rows})
				return
			}
			if operation == "run-logs" {
				data, e := d.Svc.CILogs(r.Context(), repo.FullName, id, false)
				if e != nil {
					ciHTTPError(w, e)
					return
				}
				w.Header().Set("Content-Type", "application/zip")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(200)
				_, _ = w.Write(data)
				return
			}
			if e := d.Svc.CIAction(r.Context(), repo.FullName, id, operation); e != nil {
				ciHTTPError(w, e)
				return
			}
			if selected.Kind == "forgejo" && operation != "cancel" {
				w.Header().Set("X-AGS-CI-Rerun-Scope", "workflow")
			}
			status := http.StatusCreated
			if operation == "cancel" {
				status = http.StatusAccepted
			}
			respond.JSON(w, status, map[string]any{})
			return
		case "job", "job-logs", "job-rerun":
			id, ok := readID("job_id")
			if !ok {
				return
			}
			job, e := d.Svc.CIJob(r.Context(), repo.FullName, id)
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			if operation == "job-rerun" {
				if err := d.Svc.CIAction(r.Context(), repo.FullName, id, operation); err != nil {
					ciHTTPError(w, err)
					return
				}
				if selected.Kind == "forgejo" {
					w.Header().Set("X-AGS-CI-Rerun-Scope", "workflow")
				}
				respond.JSON(w, http.StatusCreated, map[string]any{})
				return
			}
			if operation == "job" {
				respond.JSON(w, 200, ciJobJSON(job, base))
				return
			}
			data, e := d.Svc.CILogs(r.Context(), repo.FullName, id, true)
			if e != nil {
				ciHTTPError(w, e)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
			return
		case "checks-for-ref":
			d.listExternalCheckRunsForRef(w, r, *repo, base)
			return
		case "artifact-download":
			id, ok := readID("artifact_id")
			if !ok {
				return
			}
			data, err := d.Svc.CIArtifactDownload(r.Context(), repo.FullName, id)
			if err != nil {
				ciHTTPError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)
			return
		case "run-artifacts", "repo-artifacts":
			if operation == "run-artifacts" {
				id, ok := readID("run_id")
				if !ok {
					return
				}
				artifacts, err := d.Svc.CIArtifacts(r.Context(), repo.FullName, id)
				if err != nil {
					ciHTTPError(w, err)
					return
				}
				rows := make([]any, 0, len(artifacts))
				for _, a := range artifacts {
					rows = append(rows, map[string]any{"id": a.ID, "name": a.Artifact.Name, "size_in_bytes": a.Artifact.Size, "expired": a.Artifact.Expired, "created_at": a.Artifact.CreatedAt, "updated_at": a.Artifact.UpdatedAt, "expires_at": a.Artifact.ExpiresAt, "url": fmt.Sprintf("%s/actions/artifacts/%d", base, a.ID), "archive_download_url": fmt.Sprintf("%s/actions/artifacts/%d/zip", base, a.ID), "workflow_run": map[string]any{"id": a.RunID}})
				}
				respond.JSON(w, 200, map[string]any{"total_count": len(rows), "artifacts": rows})
				return
			}
			ciHTTPError(w, cibackend.ErrUnsupported)
			return
		default:
			respond.Error(w, 501, "Selected CI backend does not expose this Actions operation")
			return
		}
	}
}

func ciRunPagination(query url.Values) (int, int, bool) {
	values := []int{1, 30}
	for i, field := range []string{"page", "per_page"} {
		raw, exists := query[field]
		if !exists {
			continue
		}
		if len(raw) != 1 {
			return 0, 0, false
		}
		n, err := strconv.Atoi(raw[0])
		if err != nil || n < 1 || strconv.Itoa(n) != raw[0] {
			return 0, 0, false
		}
		values[i] = n
	}
	return values[0], values[1], values[0] <= 1000 && values[1] <= 100
}

func ciHTTPError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		status = 401
	case errors.Is(err, service.ErrForbidden), errors.Is(err, cibackend.ErrForbidden):
		status = 403
	case errors.Is(err, service.ErrNotFound), errors.Is(err, cibackend.ErrNotFound):
		status = 404
	case errors.Is(err, cibackend.ErrUnsupported):
		status = 501
	case errors.Is(err, service.ErrConflict), errors.Is(err, cibackend.ErrConflict):
		status = 409
	case errors.Is(err, service.ErrValidation):
		status = 422
	}
	respond.Error(w, status, service.CIErrorMessage(err))
}
func ciRunJSON(v service.CIRun, base string, excludePullRequests bool) map[string]any {
	r := v.Run
	if excludePullRequests {
		v.PullRequests = nil
	}
	pulls := make([]any, 0, len(v.PullRequests))
	for _, pr := range v.PullRequests {
		pulls = append(pulls, map[string]any{"id": pr.ID, "number": pr.Number, "url": fmt.Sprintf("%s/pulls/%d", base, pr.Number), "head": map[string]any{"ref": pr.HeadRef, "sha": r.HeadSHA, "repo": map[string]any{"id": pr.HeadRepositoryID}}, "base": map[string]any{"ref": pr.BaseRef, "repo": map[string]any{"id": pr.RepositoryID}}})
	}
	return map[string]any{
		"id": v.ID, "node_id": base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("CIRun:%d", v.ID))), "name": r.Name, "display_title": r.Name, "head_branch": nilIfEmpty(v.HeadBranch), "head_sha": r.HeadSHA, "path": r.Workflow, "run_number": r.Number, "run_attempt": r.Attempt, "event": r.Event, "status": r.Status, "conclusion": nilIfEmpty(r.Conclusion), "workflow_id": v.WorkflowID, "created_at": r.CreatedAt, "updated_at": r.UpdatedAt, "run_started_at": r.StartedAt, "html_url": r.URL,
		"url": fmt.Sprintf("%s/actions/runs/%d", base, v.ID), "jobs_url": fmt.Sprintf("%s/actions/runs/%d/jobs", base, v.ID), "logs_url": fmt.Sprintf("%s/actions/runs/%d/logs", base, v.ID), "check_suite_id": v.ID, "check_suite_node_id": fmt.Sprintf("CISuite:%d", v.ID), "pull_requests": pulls, "actor": nil, "triggering_actor": nil, "ags_ci_backend": v.Backend, "ags_ci_provider_ref": r.Branch,
	}
}
func ciJobJSON(v service.CIJob, base string) map[string]any {
	j := v.Job
	steps := make([]map[string]any, 0, len(j.Steps))
	for _, step := range j.Steps {
		steps = append(steps, map[string]any{"name": step.Name, "number": step.Number, "status": nilIfEmpty(step.Status), "conclusion": nilIfEmpty(step.Conclusion), "started_at": step.StartedAt, "completed_at": step.CompletedAt})
	}
	return map[string]any{"id": v.ID, "run_id": v.RunID, "name": j.Name, "head_sha": j.HeadSHA, "status": j.Status, "conclusion": nilIfEmpty(j.Conclusion), "html_url": j.URL, "url": fmt.Sprintf("%s/actions/jobs/%d", base, v.ID), "run_url": fmt.Sprintf("%s/actions/runs/%d", base, v.RunID), "started_at": j.StartedAt, "completed_at": j.CompletedAt, "steps": steps, "ags_steps_status": v.StepsStatus, "labels": []string{}, "ags_ci_backend": v.Backend}
}
func ciCheckRunJSON(value service.CIJob, base string) map[string]any {
	j := value.Job
	return map[string]any{"id": value.ID, "name": j.Name, "head_sha": j.HeadSHA, "status": j.Status, "conclusion": nilIfEmpty(j.Conclusion), "started_at": j.StartedAt, "completed_at": j.CompletedAt, "html_url": j.URL, "url": fmt.Sprintf("%s/check-runs/%d", base, value.ID), "check_suite": map[string]any{"id": value.RunID}, "output": map[string]any{"title": j.Name, "summary": "CI job status; structured annotations are not projected. See job logs."}, "ags_ci_backend": value.Backend, "ags_annotations_status": "not-projected"}
}

func ciCheckFromObservation(check service.CICheck, base string) map[string]any {
	var id any
	if n, err := strconv.ParseUint(check.ID, 10, 64); err == nil {
		id = n
	}
	return map[string]any{
		"id": id, "name": check.Name, "head_sha": "", "status": check.Status, "conclusion": nilIfEmpty(check.Conclusion),
		"started_at": check.StartedAt, "completed_at": check.CompletedAt, "html_url": check.URL,
		"details_url": check.URL, "url": fmt.Sprintf("%s/check-runs/%s", base, check.ID),
		"check_suite": map[string]any{"id": check.RunID},
		"output":      map[string]any{"title": check.Name, "summary": "CI job status; structured annotations are not projected. See job logs."},
	}
}

// listExternalCheckRunsForRef projects the selected backend's jobs for one commit.
// gh pr checks uses GraphQL; this is the REST surface used by gh api and other clients.
func (d *Deps) listExternalCheckRunsForRef(w http.ResponseWriter, r *http.Request, repo db.Repository, base string) {
	page, perPage, valid := ciRunPagination(r.URL.Query())
	if !valid {
		respond.Error(w, http.StatusUnprocessableEntity, "invalid check-run pagination")
		return
	}
	ref := chi.URLParam(r, "ref")
	sha := ref
	if len(sha) != 40 {
		if d.Svc.Git == nil {
			respond.Error(w, http.StatusNotImplemented, "Checks API compatibility for unresolved refs requires the Git backend")
			return
		}
		resolved, err := d.Svc.Git.HeadSHA(r.Context(), repo.FullName, ref)
		if err != nil {
			respond.Error(w, http.StatusNotFound, fmt.Sprintf("Ref %q not found", ref))
			return
		}
		sha = resolved
	}
	observed, err := d.Svc.ReadCIChecksForSHA(r.Context(), repo, sha)
	if err != nil {
		ciHTTPError(w, err)
		return
	}
	// Service observations gather independent workflows from a map. Sort their
	// durable IDs before slicing, so separate pages cannot reorder the same facts.
	sort.Slice(observed.Checks, func(i, j int) bool { return observed.Checks[i].ID < observed.Checks[j].ID })
	rows := make([]any, 0, len(observed.Checks))
	for _, check := range observed.Checks {
		if strings.HasPrefix(check.ID, "required:") {
			continue
		}
		row := ciCheckFromObservation(check, base)
		row["head_sha"] = sha
		rows = append(rows, row)
	}
	total := len(rows)
	rows = paginate(w, r, d.Svc.APIBaseURL(), rows, page, perPage)
	respond.JSON(w, 200, map[string]any{"total_count": total, "check_runs": rows})
}

func ciWorkflowJSON(value service.CIWorkflow, base string) map[string]any {
	w := value.Workflow
	return map[string]any{"id": value.ID, "name": w.Name, "path": w.Path, "state": w.State, "html_url": w.URL, "created_at": w.CreatedAt, "updated_at": w.UpdatedAt, "url": fmt.Sprintf("%s/actions/workflows/%d", base, value.ID), "ags_ci_backend": value.Backend}
}
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// HeadRepo retains the same repository visibility check as GET without forcing
// a JSON body. Stock gh uses HEAD for its browse/discovery path.
func (d *Deps) HeadRepo(w http.ResponseWriter, r *http.Request) {
	if d.mustGetRepo(w, r) == nil {
		return
	}
	w.WriteHeader(http.StatusOK)
}
