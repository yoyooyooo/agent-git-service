package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"gorm.io/gorm"
)

// CIRunPullRequest is a native identity associated with one provider run. The
// run's commit remains separate from the PR's current head after a force push.
type CIRunPullRequest struct {
	ID, RepositoryID, HeadRepositoryID uint
	Number                             int
	HeadRef, BaseRef                   string
}

func ciProjectionSourceMatches(sel cibackend.Selection, projection db.PullRequestProjection) bool {
	origin, err := url.Parse(sel.Origin)
	if err != nil {
		return false
	}
	projected, err := url.Parse(projection.ExternalURL)
	if err != nil || projected.User != nil || projected.RawQuery != "" || projected.Fragment != "" || origin.Scheme != projected.Scheme || !strings.EqualFold(origin.Host, projected.Host) {
		return false
	}
	expectedPath := strings.TrimRight(origin.Path, "/") + "/" + sel.Binding.Repository + "/pulls/" + strconv.Itoa(projection.ExternalNumber)
	return strings.TrimRight(projected.Path, "/") == expectedPath
}

func ciProjectionBranch(projection db.PullRequestProjection, repo db.Repository) string {
	pr := projection.PullRequest
	if projection.RepositoryID != repo.ID || pr.RepositoryID != repo.ID || pr.ID != projection.PullRequestID || pr.Number <= 0 || pr.HeadRef == "" || projection.SourceBranch != "" && projection.SourceBranch != pr.HeadRef {
		return ""
	}
	return pr.HeadRef
}

func ciRunAttributionPR(run cibackend.Run) (int, bool) {
	if run.Event != "pull_request" && !strings.HasPrefix(run.Event, "pull_request_") {
		return 0, false
	}
	if !strings.HasPrefix(run.Branch, "#") {
		return 0, true
	}
	if len(run.PullRequests) != 1 || run.PullRequests[0] <= 0 || run.Branch != "#"+strconv.Itoa(run.PullRequests[0]) {
		return 0, true
	}
	return run.PullRequests[0], true
}

type ciRunNativeAttribution struct {
	HeadBranch   string
	PullRequests []CIRunPullRequest
}

func (s *Service) ciRunAttribution(ctx context.Context, repo db.Repository, sel cibackend.Selection, run cibackend.Run, cache map[int]ciRunNativeAttribution) (ciRunNativeAttribution, error) {
	ordinary := ciRunNativeAttribution{HeadBranch: run.Branch}
	if sel.Kind != "forgejo" {
		return ordinary, nil
	}
	number, providerPR := ciRunAttributionPR(run)
	if !providerPR {
		return ordinary, nil
	}
	if number == 0 {
		return ciRunNativeAttribution{}, nil
	}
	if result, ok := cache[number]; ok {
		return result, nil
	}
	var projection db.PullRequestProjection
	err := s.DBForCtx(ctx).Preload("PullRequest").Where("repository_id = ? AND provider = ? AND external_repo = ? AND external_number = ?", repo.ID, ProjectionProviderForgejo, sel.Binding.Repository, number).First(&projection).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return ciRunNativeAttribution{}, err
	}
	result := ciRunNativeAttribution{}
	branch := ciProjectionBranch(projection, repo)
	if branch != "" && ciProjectionSourceMatches(sel, projection) {
		pr := projection.PullRequest
		result.HeadBranch = branch
		result.PullRequests = []CIRunPullRequest{{ID: pr.ID, Number: pr.Number, RepositoryID: pr.RepositoryID, HeadRepositoryID: pr.HeadRepositoryID, HeadRef: branch, BaseRef: pr.BaseRef}}
	}
	if cache != nil {
		cache[number] = result
	}
	return result, nil
}

// A branch may have several historical PRs. Each exact provider ref has its own
// ordered inventory. Observe only those refs before filtering and paginating.
// This uses the existing single-branch protocol, including older log bridges.
const ciBranchRunPageBudget = 100

func (s *Service) ciBranchProviderRefs(ctx context.Context, repo db.Repository, sel cibackend.Selection, branch string) ([]string, error) {
	var projections []db.PullRequestProjection
	err := s.DBForCtx(ctx).Preload("PullRequest").
		Joins("JOIN pull_requests AS pr ON pr.id = pull_request_projections.pull_request_id AND pr.repository_id = pull_request_projections.repository_id").
		Where("pull_request_projections.repository_id = ? AND pull_request_projections.provider = ? AND pull_request_projections.external_repo = ? AND pr.head_ref = ?", repo.ID, ProjectionProviderForgejo, sel.Binding.Repository, branch).
		Limit(ciBranchRunPageBudget + 1).Find(&projections).Error
	if err != nil {
		return nil, err
	}
	if len(projections) > ciBranchRunPageBudget {
		return nil, fmt.Errorf("%w: CI branch projection budget exceeded", cibackend.ErrUnavailable)
	}
	refs := []string{branch}
	seen := map[string]bool{branch: true}
	for _, projection := range projections {
		if projection.ExternalNumber <= 0 || ciProjectionBranch(projection, repo) != branch || !ciProjectionSourceMatches(sel, projection) {
			continue
		}
		ref := "#" + strconv.Itoa(projection.ExternalNumber)
		if !seen[ref] {
			refs = append(refs, ref)
			seen[ref] = true
		}
	}
	if len(refs) > ciBranchRunPageBudget {
		return nil, fmt.Errorf("%w: CI branch query budget exceeded", cibackend.ErrUnavailable)
	}
	sort.Strings(refs)
	return refs, nil
}

func (s *Service) forgejoBranchRuns(ctx context.Context, repo db.Repository, sel cibackend.Selection, query cibackend.Query, attributions map[int]ciRunNativeAttribution) (cibackend.Runs, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if query.Page == 0 {
		query.Page = 1
	}
	if query.PerPage == 0 {
		query.PerPage = 30
	}
	if query.Page < 1 || query.Page > 1000 || query.PerPage < 1 || query.PerPage > 100 {
		return cibackend.Runs{}, ErrValidation
	}
	refs, err := s.ciBranchProviderRefs(ctx, repo, sel, query.Branch)
	if err != nil {
		return cibackend.Runs{}, err
	}
	// Ordinary branches without projected PRs keep the indexed single-page path.
	if len(refs) == 1 && !strings.HasPrefix(query.Branch, "#") {
		return sel.Backend.Runs(ctx, sel.Binding.Repository, query)
	}
	requests := 0
	seen, numbers := map[string]bool{}, map[int64]bool{}
	items := []cibackend.Run{}
	for _, ref := range refs {
		providerQuery := query
		providerQuery.Branch, providerQuery.Page, providerQuery.PerPage = ref, 1, 100
		total := -1
		var previous int64
		for {
			if err := ctx.Err(); err != nil {
				return cibackend.Runs{}, err
			}
			if requests == ciBranchRunPageBudget {
				return cibackend.Runs{}, fmt.Errorf("%w: CI branch run observation budget exceeded", cibackend.ErrUnavailable)
			}
			requests++
			found, err := sel.Backend.Runs(ctx, sel.Binding.Repository, providerQuery)
			if err != nil {
				return cibackend.Runs{}, err
			}
			start := min((providerQuery.Page-1)*providerQuery.PerPage, found.Total)
			if found.Total < 0 || len(found.Items) != min(providerQuery.PerPage, found.Total-start) || found.Complete != (start+len(found.Items) == found.Total) || total >= 0 && found.Total != total {
				return cibackend.Runs{}, fmt.Errorf("%w: CI branch run inventory changed during observation", cibackend.ErrUnavailable)
			}
			total = found.Total
			for _, run := range found.Items {
				if !cibackend.MatchesRunQuery(run, providerQuery) || run.Key == "" || run.Number <= 0 || seen[run.Key] || numbers[run.Number] || previous > 0 && run.Number >= previous {
					return cibackend.Runs{}, cibackend.ErrInvalid
				}
				seen[run.Key], numbers[run.Number], previous = true, true, run.Number
				attribution, err := s.ciRunAttribution(ctx, repo, sel, run, attributions)
				if err != nil {
					return cibackend.Runs{}, err
				}
				if attribution.HeadBranch == query.Branch {
					items = append(items, run)
				}
			}
			if found.Complete {
				break
			}
			providerQuery.Page++
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Number > items[j].Number })
	total := len(items)
	start, end := min((query.Page-1)*query.PerPage, total), min(query.Page*query.PerPage, total)
	return cibackend.Runs{Items: items[start:end], Total: total, Complete: end == total}, nil
}
