package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Keep externally mapped IDs disjoint from native Actions IDs and within exact
// JSON/JavaScript integer range. Unknown or retired mappings never fall through.
const CIExternalIDBase uint64 = 1 << 52

type CIRun struct {
	ID           uint64
	WorkflowID   uint64
	Run          cibackend.Run
	Backend      string
	HeadBranch   string
	PullRequests []CIRunPullRequest
}
type CIJob struct {
	ID          uint64
	RunID       uint64
	Job         cibackend.Job
	Backend     string
	StepsStatus string
}
type CIRuns struct {
	Runs     []CIRun
	Total    int
	Complete bool
	Backend  string
}
type CICheck struct {
	ID                                             string
	RunID                                          uint64
	Name, Status, Conclusion, URL, Workflow, Event string
	Required                                       bool
	StartedAt, CompletedAt                         *time.Time
}
type CIChecks struct {
	Backend, HeadSHA string
	RequiredKnown    bool
	Checks           []CICheck
}

func (s *Service) CISelection(repository string) (cibackend.Selection, error) {
	return s.CI.Select(repository)
}
func (s *Service) ciScope(ctx context.Context, repository string) (db.Repository, cibackend.Selection, error) {
	repo, e := s.GetRepo(ctx, repository)
	if e != nil {
		return repo, cibackend.Selection{}, e
	}
	selected, e := s.CISelection(repository)
	if e != nil {
		return repo, selected, e
	}
	if selected.Name == "native" {
		return repo, selected, cibackend.ErrUnsupported
	}
	return repo, selected, nil
}
func (s *Service) mapCI(ctx context.Context, repo db.Repository, sel cibackend.Selection, kind, id, parent string) (uint64, error) {
	if id == "" || len(id) > 128 || len(parent) > 128 {
		return 0, cibackend.ErrInvalid
	}
	row := db.CIResource{RepositoryID: repo.ID, Namespace: sel.Namespace, ExternalRepository: sel.Binding.Repository, Kind: kind, ExternalID: id, ParentID: parent}
	database := s.DBForCtx(ctx)
	if e := database.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; e != nil {
		return 0, e
	}
	if e := database.Where("repository_id = ? AND namespace = ? AND external_repository = ? AND kind = ? AND external_id = ?", repo.ID, sel.Namespace, sel.Binding.Repository, kind, id).First(&row).Error; e != nil {
		return 0, e
	}
	if row.ParentID != parent || row.ID == 0 || uint64(row.ID) >= CIExternalIDBase {
		return 0, cibackend.ErrInvalid
	}
	return CIExternalIDBase + uint64(row.ID), nil
}
func (s *Service) resolveCI(ctx context.Context, repo db.Repository, sel cibackend.Selection, kind string, id uint64) (db.CIResource, error) {
	var row db.CIResource
	if id <= CIExternalIDBase || id >= 2*CIExternalIDBase {
		return row, ErrNotFound
	}
	if e := s.DBForCtx(ctx).Where("id = ? AND repository_id = ? AND namespace = ? AND external_repository = ? AND kind = ?", id-CIExternalIDBase, repo.ID, sel.Namespace, sel.Binding.Repository, kind).First(&row).Error; e != nil {
		return row, wrapErr(e)
	}
	return row, nil
}
func (s *Service) ciRun(ctx context.Context, repo db.Repository, sel cibackend.Selection, run cibackend.Run) (CIRun, error) {
	return s.ciRunWithAttribution(ctx, repo, sel, run, nil)
}

func (s *Service) ciRunWithAttribution(ctx context.Context, repo db.Repository, sel cibackend.Selection, run cibackend.Run, attributions map[int]ciRunNativeAttribution) (CIRun, error) {
	attribution, e := s.ciRunAttribution(ctx, repo, sel, run, attributions)
	if e != nil {
		return CIRun{}, e
	}
	id, e := s.mapCI(ctx, repo, sel, "run", run.Key, "")
	if e != nil {
		return CIRun{}, e
	}
	workflow, e := s.mapCI(ctx, repo, sel, "workflow", run.Workflow, "")
	if e != nil {
		return CIRun{}, e
	}
	return CIRun{ID: id, WorkflowID: workflow, Run: run, Backend: sel.Name, HeadBranch: attribution.HeadBranch, PullRequests: attribution.PullRequests}, nil
}
func (s *Service) CIRuns(ctx context.Context, repository string, query cibackend.Query) (CIRuns, error) {
	repo, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return CIRuns{}, e
	}
	if sel.Name == "none" {
		return CIRuns{Runs: []CIRun{}, Backend: "none", Complete: true}, nil
	}
	if query.Workflow != "" {
		id, e := strconv.ParseUint(query.Workflow, 10, 64)
		if e != nil {
			return CIRuns{}, ErrValidation
		}
		m, e := s.resolveCI(ctx, repo, sel, "workflow", id)
		if e != nil {
			return CIRuns{}, e
		}
		query.Workflow = m.ExternalID
	}
	var found cibackend.Runs
	attributions := map[int]ciRunNativeAttribution{}
	if sel.Kind == "forgejo" && query.Branch != "" {
		found, e = s.forgejoBranchRuns(ctx, repo, sel, query, attributions)
	} else {
		found, e = sel.Backend.Runs(ctx, sel.Binding.Repository, query)
	}
	if e != nil {
		return CIRuns{}, ciError(e)
	}
	out := CIRuns{Runs: []CIRun{}, Total: found.Total, Complete: found.Complete, Backend: sel.Name}
	for _, run := range found.Items {
		// Do not rely on a provider actually honoring its query parameters.
		providerQuery := query
		if sel.Kind == "forgejo" {
			providerQuery.Branch = ""
		}
		if !cibackend.MatchesRunQuery(run, providerQuery) {
			continue
		}
		r, e := s.ciRunWithAttribution(ctx, repo, sel, run, attributions)
		if e != nil {
			return CIRuns{}, e
		}
		if sel.Kind == "forgejo" && query.Branch != "" && r.HeadBranch != query.Branch {
			return CIRuns{}, fmt.Errorf("%w: CI branch attribution changed during observation", cibackend.ErrUnavailable)
		}
		out.Runs = append(out.Runs, r)
	}
	return out, nil
}

// CIReadRun accepts typed read selectors without changing numeric ID semantics
// or widening mutation routes. Repository access is checked before any selector
// is resolved by the configured backend.
func (s *Service) CIReadRun(ctx context.Context, repository, selector string) (CIRun, error) {
	repo, sel, err := s.ciScope(ctx, repository)
	if err != nil {
		return CIRun{}, err
	}
	if id, err := strconv.ParseUint(selector, 10, 64); err == nil && id > 0 {
		return s.CIRun(ctx, repository, id)
	}
	backend, ok := sel.Backend.(cibackend.RunSelectorBackend)
	if !ok || sel.Kind != "forgejo" {
		return CIRun{}, ErrValidation
	}
	run, err := backend.RunBySelector(ctx, sel.Binding.Repository, selector)
	if err != nil {
		if errors.Is(err, cibackend.ErrInvalidRunSelector) {
			return CIRun{}, ErrValidation
		}
		return CIRun{}, ciError(err)
	}
	return s.ciRun(ctx, repo, sel, run)
}

func (s *Service) CIRun(ctx context.Context, repository string, id uint64) (CIRun, error) {
	repo, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return CIRun{}, e
	}
	if sel.Backend == nil {
		return CIRun{}, ErrNotFound
	}
	m, e := s.resolveCI(ctx, repo, sel, "run", id)
	if e != nil {
		return CIRun{}, e
	}
	r, e := sel.Backend.Run(ctx, sel.Binding.Repository, m.ExternalID)
	if e != nil {
		return CIRun{}, ciError(e)
	}
	if r.Key != m.ExternalID {
		return CIRun{}, cibackend.ErrInvalid
	}
	return s.ciRun(ctx, repo, sel, r)
}
func (s *Service) CIJobs(ctx context.Context, repository string, id uint64) ([]CIJob, error) {
	run, e := s.CIRun(ctx, repository, id)
	if e != nil {
		return nil, e
	}
	repo, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return nil, e
	}
	jobs, e := sel.Backend.Jobs(ctx, sel.Binding.Repository, run.Run.Key)
	if e != nil {
		return nil, ciError(e)
	}
	if !jobs.Complete {
		return nil, cibackend.ErrUnavailable
	}
	out := make([]CIJob, 0, len(jobs.Items))
	seen := map[string]bool{}
	for _, j := range jobs.Items {
		if j.Run != run.Run.Key || j.HeadSHA != "" && j.HeadSHA != run.Run.HeadSHA || seen[j.Key] {
			return nil, cibackend.ErrInvalid
		}
		seen[j.Key] = true
		j.HeadSHA = run.Run.HeadSHA
		steps, status := ciJobSteps(ctx, sel.Backend, sel.Binding.Repository, run.Run, j)
		j.Steps = steps
		id, e := s.mapCI(ctx, repo, sel, "job", j.Key, j.Run)
		if e != nil {
			return nil, e
		}
		out = append(out, CIJob{ID: id, RunID: run.ID, Job: j, Backend: sel.Name, StepsStatus: status})
	}
	return out, nil
}
func (s *Service) CIJob(ctx context.Context, repository string, id uint64) (CIJob, error) {
	repo, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return CIJob{}, e
	}
	if sel.Backend == nil {
		return CIJob{}, ErrNotFound
	}
	m, e := s.resolveCI(ctx, repo, sel, "job", id)
	if e != nil {
		return CIJob{}, e
	}
	job, e := sel.Backend.Job(ctx, sel.Binding.Repository, m.ExternalID)
	if e != nil {
		return CIJob{}, ciError(e)
	}
	if job.Key != m.ExternalID || job.Run != m.ParentID {
		return CIJob{}, cibackend.ErrInvalid
	}
	run, e := sel.Backend.Run(ctx, sel.Binding.Repository, m.ParentID)
	if e != nil {
		return CIJob{}, ciError(e)
	}
	if run.Key != m.ParentID || job.HeadSHA != "" && job.HeadSHA != run.HeadSHA {
		return CIJob{}, cibackend.ErrInvalid
	}
	mapped, e := s.ciRun(ctx, repo, sel, run)
	if e != nil {
		return CIJob{}, e
	}
	job.HeadSHA = run.HeadSHA
	steps, status := ciJobSteps(ctx, sel.Backend, sel.Binding.Repository, run, job)
	job.Steps = steps
	return CIJob{ID: id, RunID: mapped.ID, Job: job, Backend: sel.Name, StepsStatus: status}, nil
}

func ciJobSteps(ctx context.Context, backend cibackend.Backend, repo string, run cibackend.Run, job cibackend.Job) ([]cibackend.Step, string) {
	if steps, ok := backend.(cibackend.StepBackend); ok {
		result, err := steps.JobSteps(ctx, repo, run, job)
		if err != nil {
			// Steps are optional metadata. Keep all access/binding checks in the
			// adapter and discard even partial data on failure, not the job itself.
			return nil, cibackend.DiagnosticStatus(err)
		}
		if len(result) == 0 && job.Status == "completed" {
			return result, "missing"
		}
		return result, "available"
	}
	if job.Steps == nil {
		return nil, "not-projected"
	}
	return job.Steps, "available"
}
func (s *Service) CILogs(ctx context.Context, repository string, id uint64, job bool) ([]byte, error) {
	_, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return nil, e
	}
	if sel.Backend == nil {
		return nil, ErrNotFound
	}
	if job {
		j, e := s.CIJob(ctx, repository, id)
		if e != nil {
			return nil, e
		}
		b, e := sel.Backend.JobLogs(ctx, sel.Binding.Repository, j.Job.Key)
		return b, ciError(e)
	}
	r, e := s.CIRun(ctx, repository, id)
	if e != nil {
		return nil, e
	}
	b, e := sel.Backend.RunLogs(ctx, sel.Binding.Repository, r.Run.Key)
	if e != nil {
		return nil, ciError(e)
	}
	if e = cibackend.ValidateLogArchive(b); e != nil {
		return nil, e
	}
	return b, nil
}
func (s *Service) CIAction(ctx context.Context, repository string, id uint64, action string) error {
	repo, sel, e := s.ciScope(ctx, repository)
	if e != nil {
		return e
	}
	if sel.Backend == nil {
		return ErrNotFound
	}
	user, e := s.GetCurrentUser(ctx)
	if e != nil {
		return e
	}
	permission, e := s.HasRepoAccess(ctx, repo.ID, user.ID)
	if e != nil {
		return e
	}
	if !permission.AtLeast(RepoPermissionWrite) {
		return ErrForbidden
	}
	if action == "job-rerun" {
		job, err := s.CIJob(ctx, repository, id)
		if err != nil {
			return err
		}
		run, err := s.CIRun(ctx, repository, job.RunID)
		if err != nil {
			return err
		}
		if run.Run.Status != "completed" {
			return ErrConflict
		}
		if sel.Kind == "forgejo" {
			return ciError(sel.Backend.Action(ctx, sel.Binding.Repository, run.Run.Key, "rerun"))
		}
		return ciError(sel.Backend.Action(ctx, sel.Binding.Repository, job.Job.Key, action))
	}
	run, e := s.CIRun(ctx, repository, id)
	if e != nil {
		return e
	}
	if (action == "rerun" || action == "rerun-failed-jobs") && run.Run.Status != "completed" {
		return ErrConflict
	}
	// No mutation fallback, no automatic retry. Transport failure is an unknown
	// external result; callers must observe this exact run before another request.
	return ciError(sel.Backend.Action(ctx, sel.Binding.Repository, run.Run.Key, action))
}
func ciError(err error) error {
	if errors.Is(err, cibackend.ErrNotFound) {
		return ErrNotFound
	}
	if errors.Is(err, cibackend.ErrForbidden) {
		return ErrForbidden
	}
	if errors.Is(err, cibackend.ErrConflict) {
		return ErrConflict
	}
	return err
}

// ReadCIChecksForSHA returns checks whose run commit is the requested SHA.
// Callers that only have a commit, such as REST check-runs, must not also
// require the provider display branch to equal that SHA or ref.
func (s *Service) ReadCIChecksForSHA(ctx context.Context, repo db.Repository, sha string) (CIChecks, error) {
	return s.readCIChecks(ctx, db.PullRequest{RepositoryID: repo.ID, Repository: repo, HeadSHA: sha, State: db.StateOpen}, false)
}

func (s *Service) ReadCIChecks(ctx context.Context, pr db.PullRequest) (CIChecks, error) {
	return s.readCIChecks(ctx, pr, true)
}

func (s *Service) readCIChecks(ctx context.Context, pr db.PullRequest, matchBranch bool) (CIChecks, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	repo, sel, e := s.ciScope(ctx, pr.Repository.FullName)
	if e != nil {
		return CIChecks{}, e
	}
	required, known, e := s.CIRequiredChecks(ctx, pr)
	if e != nil {
		return CIChecks{}, e
	}
	out := CIChecks{Backend: sel.Name, HeadSHA: pr.HeadSHA, Checks: []CICheck{}, RequiredKnown: known}
	if pr.HeadSHA == "" || sel.Name == "none" {
		for name := range required {
			out.Checks = append(out.Checks, CICheck{ID: "required:" + name, Name: name, Status: "queued", Required: true})
		}
		return out, nil
	}
	pending := map[string]bool{}
	for name := range required {
		pending[name] = true
	}
	seenChecks := map[string]bool{}
	// Bounded traversal must be complete before claiming missing required checks.
	newest := map[string]cibackend.Run{}
	for page := 1; page <= 10; page++ {
		found, e := sel.Backend.Runs(ctx, sel.Binding.Repository, cibackend.Query{HeadSHA: pr.HeadSHA, Page: page, PerPage: 100})
		if e != nil {
			return out, ciError(e)
		}
		for _, run := range found.Items {
			if run.HeadSHA != pr.HeadSHA {
				continue
			}
			providerNumber, providerPR := ciRunAttributionPR(run)
			if matchBranch && sel.Kind == "forgejo" && providerPR {
				// Forgejo may label PR runs #<provider-number>; use a durable projection,
				// even when that label is also a real Git branch name.
				var projection db.PullRequestProjection
				if providerNumber == 0 {
					continue
				}
				e := s.DBForCtx(ctx).Where("pull_request_id = ? AND repository_id = ? AND provider = ? AND external_repo = ?", pr.ID, repo.ID, "forgejo", sel.Binding.Repository).First(&projection).Error
				if e != nil {
					if errors.Is(e, gorm.ErrRecordNotFound) {
						continue
					}
					return out, e
				}
				projection.PullRequest = pr
				if !ciProjectionSourceMatches(sel, projection) || ciProjectionBranch(projection, repo) != pr.HeadRef || projection.LastSyncedSHA != pr.HeadSHA || projection.ExternalNumber != providerNumber {
					continue
				}
			} else if matchBranch && run.Branch != pr.HeadRef {
				continue
			}
			previous, ok := newest[run.Workflow]
			if !ok || preferObservedCIRun(run, previous) {
				newest[run.Workflow] = run
			}
		}
		if found.Complete {
			break
		}
		if page == 10 {
			return out, fmt.Errorf("%w: incomplete CI run observation", cibackend.ErrUnavailable)
		}
	}
	for _, run := range newest {
		view, e := s.ciRun(ctx, repo, sel, run)
		if e != nil {
			return out, e
		}
		jobs, e := sel.Backend.Jobs(ctx, sel.Binding.Repository, run.Key)
		if e != nil {
			return out, ciError(e)
		}
		if !jobs.Complete {
			return out, cibackend.ErrUnavailable
		}
		if ciRunNeedsCheck(run, jobs.Items) {
			// This is the provider run's existing identity, not a task. A run
			// and a real job may share a display name; only duplicate real job
			// names below are ambiguous. Required policy still checks every match.
			out.Checks = append(out.Checks, CICheck{ID: fmt.Sprint(view.ID), RunID: view.ID, Name: run.Name, Status: run.Status, Conclusion: run.Conclusion, URL: run.URL, Workflow: run.Name, Event: run.Event, Required: required[run.Name], StartedAt: run.StartedAt})
			delete(pending, run.Name)
		}
		for _, j := range jobs.Items {
			if j.Run != run.Key || j.HeadSHA != "" && j.HeadSHA != pr.HeadSHA {
				return out, cibackend.ErrInvalid
			}
			identity := ciCheckIdentity(run.Workflow, j.Name)
			if seenChecks[identity] {
				return out, fmt.Errorf("%w: ambiguous CI check names", cibackend.ErrInvalid)
			}
			seenChecks[identity] = true
			id, e := s.mapCI(ctx, repo, sel, "job", j.Key, j.Run)
			if e != nil {
				return out, e
			}
			out.Checks = append(out.Checks, CICheck{ID: fmt.Sprint(id), RunID: view.ID, Name: j.Name, Status: j.Status, Conclusion: j.Conclusion, URL: j.URL, Workflow: run.Name, Event: run.Event, Required: required[j.Name], StartedAt: j.StartedAt, CompletedAt: j.CompletedAt})
			delete(pending, j.Name)
		}
	}
	for name := range pending {
		out.Checks = append(out.Checks, CICheck{ID: "required:" + name, Name: name, Status: "queued", Required: true})
	}
	return out, nil
}

// ciRunNeedsCheck keeps provider state that the visible task checks do not
// express. Forgejo may have unclaimed jobs with no task identity beside completed
// tasks. Those tasks cannot turn a pending, failed or cancelled run into success.
func ciRunNeedsCheck(run cibackend.Run, jobs []cibackend.Job) bool {
	if len(jobs) == 0 {
		return true
	}
	if run.Status == "completed" && run.Conclusion == "success" {
		return false
	}
	for _, job := range jobs {
		if run.Status != "completed" && job.Status != "completed" {
			return false
		}
		if run.Status == "completed" && job.Status == "completed" && job.Conclusion == run.Conclusion {
			return false
		}
	}
	return true
}

// ciCheckIdentity distinguishes real jobs that share a name across workflow
// files. The same job name inside one workflow stays ambiguous
// when two observations disagree. Workflow is the file identity (ci.yml), not the
// display title, so two files that both define notify-feishu-on-failure are distinct.
func ciCheckIdentity(workflow, name string) string {
	return workflow + "\x00" + name
}

// ciCheckSatisfiesRequired is true only for a completed passing conclusion.
// Callers that match several workflow files to one required name must apply
// this to every match; one success does not cover a failed or pending sibling.
func ciCheckSatisfiesRequired(check CICheck) bool {
	return check.Status == "completed" && (check.Conclusion == "success" || check.Conclusion == "neutral" || check.Conclusion == "skipped")
}

// preferObservedCIRun keeps the newest eligible run per workflow, regardless of
// event or conclusion. The caller already binds the head SHA and branch/PR.
// Run numbers break timestamp ties before attempts, which belong to one run.
func preferObservedCIRun(candidate, current cibackend.Run) bool {
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.After(current.CreatedAt)
	}
	if candidate.Number != current.Number {
		return candidate.Number > current.Number
	}
	return candidate.Attempt > current.Attempt
}

// Safe status errors deliberately omit provider response bodies and credentials.
func CIErrorMessage(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "CI resource not found in the selected backend"
	case errors.Is(err, ErrForbidden), errors.Is(err, cibackend.ErrForbidden):
		return "CI operation requires repository write access and backend permission"
	case errors.Is(err, ErrConflict), errors.Is(err, cibackend.ErrConflict):
		return "CI run cannot be rerun in its current state"
	case errors.Is(err, cibackend.ErrUnsupported):
		return "Selected CI backend does not support this operation"
	case errors.Is(err, cibackend.ErrInvalid):
		return "Selected CI backend returned inconsistent evidence"
	default:
		return "Selected CI backend could not confirm the requested result"
	}
}
