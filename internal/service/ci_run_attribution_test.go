package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
)

type ciAttributionBackend struct {
	*ciFixtureBackend
	queries     []cibackend.Query
	changeTotal bool
}

func (f *ciAttributionBackend) Runs(_ context.Context, _ string, q cibackend.Query) (cibackend.Runs, error) {
	f.queries = append(f.queries, q)
	if f.failure != nil {
		return cibackend.Runs{}, f.failure
	}
	rows := []cibackend.Run{}
	for _, run := range f.runs {
		if q.HeadSHA != "" && q.HeadSHA != run.HeadSHA || q.Branch != "" && q.Branch != run.Branch || q.Event != "" && q.Event != run.Event || q.Workflow != "" && q.Workflow != run.Workflow || q.Status != "" && q.Status != run.Status && q.Status != run.Conclusion {
			continue
		}
		rows = append(rows, run)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Number > rows[j].Number })
	if q.Page == 0 {
		q.Page = 1
	}
	if q.PerPage == 0 {
		q.PerPage = 30
	}
	total := len(rows)
	start, end := min((q.Page-1)*q.PerPage, total), min(q.Page*q.PerPage, total)
	if f.changeTotal && q.Page > 1 {
		total++
	}
	return cibackend.Runs{Items: rows[start:end], Total: total, Complete: end == total}, nil
}

func ciAttributionFixture(t *testing.T) (*Service, context.Context, db.Repository, db.PullRequest, db.PullRequestProjection, *ciAttributionBackend) {
	t.Helper()
	s, ctx, repo, pr, fake, config := ciFixture(t)
	backend := &ciAttributionBackend{ciFixtureBackend: fake}
	selected := config.Backends["builder"]
	selected.Kind = "forgejo"
	config.Backends["builder"] = selected
	checks := []string{"unit"}
	binding := config.Repositories[repo.FullName]
	binding.RequiredChecks = &checks
	config.Repositories[repo.FullName] = binding
	registry, err := cibackend.WithBackends(config, map[string]cibackend.Backend{"builder": backend})
	if err != nil {
		t.Fatal(err)
	}
	s.CI = registry
	projection := db.PullRequestProjection{PullRequestID: pr.ID, RepositoryID: repo.ID, Provider: "forgejo", ExternalRepo: "ci/project", ExternalNumber: 42, ExternalURL: "https://api.example.test/ci/project/pulls/42", SourceBranch: pr.HeadRef, LastSyncedSHA: pr.HeadSHA}
	if err := s.DB.Create(&projection).Error; err != nil {
		t.Fatal(err)
	}
	return s, ctx, repo, pr, projection, backend
}

func TestCIRunsSourceBranchPaginationIncludesHistoricalPRs(t *testing.T) {
	s, ctx, repo, pr, _, backend := ciAttributionFixture(t)
	previous := pr
	previous.ID, previous.Number, previous.State, previous.HeadSHA = 0, 2, db.StateClosed, strings.Repeat("b", 40)
	if err := s.DB.Create(&previous).Error; err != nil {
		t.Fatal(err)
	}
	projection := db.PullRequestProjection{PullRequestID: previous.ID, RepositoryID: repo.ID, Provider: "forgejo", ExternalRepo: "ci/project", ExternalNumber: 43, ExternalURL: "https://api.example.test/ci/project/pulls/43", SourceBranch: pr.HeadRef, LastSyncedSHA: previous.HeadSHA}
	if err := s.DB.Create(&projection).Error; err != nil {
		t.Fatal(err)
	}
	backend.runs = nil
	for n := 1; n <= 257; n++ {
		ref, event, prs := "#42", "pull_request", []int{42}
		switch {
		case n > 253:
			ref, event = "#42", "push" // A real branch, not PR #42.
		case n > 223:
			ref, prs = "#44", []int{44} // Same SHA, unrelated PR.
		case n > 162:
			ref, event, prs = pr.HeadRef, "push", nil
		case n > 121:
			ref, prs = "#43", []int{43}
		}
		backend.runs = append(backend.runs, cibackend.Run{Key: strconv.Itoa(n), Number: int64(n), Workflow: "ci.yml", Name: "CI", Branch: ref, Event: event, PullRequests: prs, HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "success"})
	}
	seen := map[uint64]bool{}
	for page := 1; page <= 4; page++ {
		result, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{Branch: pr.HeadRef, HeadSHA: pr.HeadSHA, Page: page, PerPage: 80})
		if err != nil {
			t.Fatal(err)
		}
		want := []int{80, 80, 63, 0}[page-1]
		if result.Total != 223 || len(result.Runs) != want || result.Complete != (page >= 3) {
			t.Fatalf("page %d: %+v", page, result)
		}
		for i, run := range result.Runs {
			if run.Run.Number != int64(223-(page-1)*80-i) || run.HeadBranch != pr.HeadRef || seen[run.ID] {
				t.Fatalf("lost, repeated or misattributed run: %+v", run)
			}
			seen[run.ID] = true
			wantPR := 1
			if run.Run.Number > 121 {
				wantPR = 2
			}
			if run.Run.Number <= 162 && (len(run.PullRequests) != 1 || run.PullRequests[0].Number != wantPR) {
				t.Fatalf("wrong historical PR association: %+v", run)
			}
		}
	}
	if len(seen) != 223 {
		t.Fatalf("saw %d runs", len(seen))
	}
	literal, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{Branch: "#42", HeadSHA: pr.HeadSHA})
	if err != nil || literal.Total != 4 || len(literal.Runs) != 4 {
		t.Fatalf("literal # branch: %+v %v", literal, err)
	}
	for _, run := range literal.Runs {
		if run.HeadBranch != "#42" || len(run.PullRequests) != 0 {
			t.Fatalf("literal branch invented a PR: %+v", run)
		}
	}
	for _, query := range backend.queries {
		if query.Branch == "" {
			t.Fatal("branch lookup scanned the entire repository")
		}
	}
}

func TestCIRunsBranchObservationFailsWithoutCompleteEvidence(t *testing.T) {
	for _, scenario := range []string{"changed_inventory", "budget"} {
		t.Run(scenario, func(t *testing.T) {
			s, ctx, repo, pr, _, backend := ciAttributionFixture(t)
			count := 101
			if scenario == "budget" {
				count = 10001
			} else {
				backend.changeTotal = true
			}
			backend.runs = nil
			for n := 1; n <= count; n++ {
				backend.runs = append(backend.runs, cibackend.Run{Key: strconv.Itoa(n), Number: int64(n), Workflow: "ci.yml", Branch: "#42", Event: "pull_request", PullRequests: []int{42}, HeadSHA: pr.HeadSHA})
			}
			result, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{Branch: pr.HeadRef, PerPage: 1})
			if !errors.Is(err, cibackend.ErrUnavailable) || len(result.Runs) != 0 {
				t.Fatalf("partial inventory became a result: %+v %v", result, err)
			}
			if len(backend.queries) > 100 {
				t.Fatalf("unbounded provider reads: %d", len(backend.queries))
			}
		})
	}
}

func TestCIRunsOrdinaryBranchRetainsIndexedPagination(t *testing.T) {
	s, ctx, repo, pr, _, backend := ciAttributionFixture(t)
	backend.runs = nil
	for n := 1; n <= 10001; n++ {
		backend.runs = append(backend.runs, cibackend.Run{Key: strconv.Itoa(n), Number: int64(n), Workflow: "ci.yml", Branch: "main", Event: "push", HeadSHA: pr.HeadSHA})
	}
	result, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{Branch: "main", Page: 2, PerPage: 1})
	if err != nil || len(result.Runs) != 1 || result.Runs[0].Run.Number != 10000 || result.Total != 10001 || len(backend.queries) != 1 {
		t.Fatalf("ordinary listing scanned history: %+v %v, %d reads", result, err, len(backend.queries))
	}
}

func TestCIRunAttributionRejectsForeignOrDriftedCoordinates(t *testing.T) {
	s, ctx, repo, pr, projection, backend := ciAttributionFixture(t)
	backend.runs[0].Branch, backend.runs[0].Event, backend.runs[0].PullRequests = "#42", "pull_request", []int{42}
	backend.runs[0].HeadSHA = strings.Repeat("c", 40) // Historical head is still this PR.
	for _, test := range []struct {
		name, url, source string
		want              bool
	}{
		{"historical_head", projection.ExternalURL, pr.HeadRef, true},
		{"other_origin", "https://other.example.test/ci/project/pulls/42", pr.HeadRef, false},
		{"other_base_path", "https://api.example.test/other/ci/project/pulls/42", pr.HeadRef, false},
		{"other_repo", "https://api.example.test/ci/other/pulls/42", pr.HeadRef, false},
		{"other_number", "https://api.example.test/ci/project/pulls/43", pr.HeadRef, false},
		{"drifted_branch", projection.ExternalURL, "different", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := s.DB.Model(&projection).Updates(map[string]any{"external_url": test.url, "source_branch": test.source}).Error; err != nil {
				t.Fatal(err)
			}
			result, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{})
			if err != nil || len(result.Runs) != 1 {
				t.Fatalf("read: %+v %v", result, err)
			}
			run := result.Runs[0]
			if test.want {
				if run.HeadBranch != pr.HeadRef || len(run.PullRequests) != 1 || run.PullRequests[0].Number != pr.Number {
					t.Fatalf("lost historical attribution: %+v", run)
				}
			} else if run.HeadBranch != "" || len(run.PullRequests) != 0 {
				t.Fatalf("unverified attribution: %+v", run)
			}
		})
	}
	backend.runs[0].Branch, backend.runs[0].PullRequests = pr.HeadSHA, nil
	unknown, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{})
	if err != nil || unknown.Runs[0].HeadBranch != "" || len(unknown.Runs[0].PullRequests) != 0 {
		t.Fatalf("PR commit ref invented a branch: %+v %v", unknown, err)
	}
	backend.runs[0].Branch, backend.runs[0].PullRequests = "#42", []int{42}
	if err := s.DB.Exec("DROP TABLE pull_request_projections").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.CIRuns(ctx, repo.FullName, cibackend.Query{}); err == nil {
		t.Fatal("projection database failure became unknown attribution")
	}
}

func TestCIChecksSeparatePRLocatorsFromLiteralNumericBranches(t *testing.T) {
	for _, scenario := range []string{"push_cannot_impersonate_pr", "pr_cannot_impersonate_branch", "literal_branch_push_is_valid"} {
		t.Run(scenario, func(t *testing.T) {
			s, ctx, repo, pr, projection, backend := ciAttributionFixture(t)
			providerNumber := 42
			if scenario != "push_cannot_impersonate_pr" {
				pr.HeadRef = "#42"
				providerNumber = 99
				if err := s.DB.Model(&pr).Update("head_ref", pr.HeadRef).Error; err != nil {
					t.Fatal(err)
				}
				if err := s.DB.Model(&projection).Updates(map[string]any{"external_number": providerNumber, "external_url": "https://api.example.test/ci/project/pulls/99", "source_branch": pr.HeadRef}).Error; err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			backend.runs = []cibackend.Run{
				{Key: "17", Number: 17, Workflow: "ci.yml", Name: "CI", Branch: fmt.Sprintf("#%d", providerNumber), Event: "pull_request", PullRequests: []int{providerNumber}, HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "failure", CreatedAt: now},
				{Key: "18", Number: 18, Workflow: "ci.yml", Name: "CI", Branch: "#42", Event: "push", PullRequests: []int{42}, HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "success", CreatedAt: now.Add(time.Minute)},
			}
			if scenario == "pr_cannot_impersonate_branch" {
				backend.runs[1].Event = "pull_request"
			}
			backend.jobs = []cibackend.Job{
				{Key: "41", Run: "17", Name: "unit", HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "failure"},
				{Key: "42", Run: "18", Name: "unit", HeadSHA: pr.HeadSHA, Status: "completed", Conclusion: "success"},
			}
			pr.Repository = repo
			checks, err := s.ReadCIChecks(ctx, pr)
			want := "failure"
			if scenario == "literal_branch_push_is_valid" {
				want = "success"
			}
			if err != nil || len(checks.Checks) != 1 || checks.Checks[0].Conclusion != want {
				t.Fatalf("wrong current-head evidence: %+v %v", checks, err)
			}
		})
	}
}
