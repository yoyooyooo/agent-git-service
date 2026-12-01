package rest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/middleware"
	"github.com/ngaut/agent-git-service/internal/rest"
	"github.com/ngaut/agent-git-service/internal/service"
)

func TestCIRunsExposeNativePRAttributionAndSourceBranch(t *testing.T) {
	database, err := db.Init("sqlite:" + filepath.Join(t.TempDir(), "attribution.db") + "?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	owner := db.User{Login: "fixture-owner", Type: db.TypeUser}
	if err := database.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Create(&db.Token{UserID: owner.ID, Value: "fixture-native-token"}).Error; err != nil {
		t.Fatal(err)
	}
	repo := db.Repository{OwnerID: owner.ID, Name: "project", FullName: "fixture-owner/project", Private: true}
	if err := database.Create(&repo).Error; err != nil {
		t.Fatal(err)
	}
	oldHead, currentHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	prs := []db.PullRequest{
		{Number: 1, RepositoryID: repo.ID, HeadRepositoryID: repo.ID, AuthorID: owner.ID, Title: "first", HeadRef: "feature/first", HeadSHA: currentHead, BaseRef: "main", State: db.StateClosed},
		{Number: 2, RepositoryID: repo.ID, HeadRepositoryID: repo.ID, AuthorID: owner.ID, Title: "second", HeadRef: "feature/second", HeadSHA: currentHead, BaseRef: "main", State: db.StateOpen},
	}
	for i := range prs {
		if err := database.Create(&prs[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	var provider *httptest.Server
	rawRun := func(id int) map[string]any {
		ref, sha, status := "#42", currentHead, "success"
		if id == 17 {
			sha, status = oldHead, "failure"
		} else if id == 18 {
			ref, status = "#43", "failure"
		}
		return map[string]any{"id": id, "index_in_repo": id, "workflow_id": "check.yml", "title": "checks", "prettyref": ref, "commit_sha": sha, "event": "pull_request", "status": status, "html_url": fmt.Sprintf("%s/ci/project/actions/runs/%d", provider.URL, id), "created": "2026-01-01T00:00:00Z", "updated": "2026-01-01T00:01:00Z"}
	}
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "token fixture-provider-token" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		const prefix = "/api/v1/repos/ci/project/actions/runs"
		if r.URL.Path == prefix {
			rows := []any{}
			for _, id := range []int{19, 18, 17} {
				row := rawRun(id)
				if sha := r.URL.Query().Get("head_sha"); sha == "" || sha == row["commit_sha"] {
					rows = append(rows, row)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(rows), "workflow_runs": rows})
			return
		}
		id, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, prefix+"/"))
		if err == nil && id >= 17 && id <= 19 {
			_ = json.NewEncoder(w).Encode(rawRun(id))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(provider.Close)
	projections := []db.PullRequestProjection{}
	for i, pr := range prs {
		projection := db.PullRequestProjection{PullRequestID: pr.ID, RepositoryID: repo.ID, Provider: "forgejo", ExternalRepo: "ci/project", ExternalNumber: 42 + i, ExternalURL: fmt.Sprintf("%s/ci/project/pulls/%d", provider.URL, 42+i), SourceBranch: pr.HeadRef, LastSyncedSHA: currentHead}
		if err := database.Create(&projection).Error; err != nil {
			t.Fatal(err)
		}
		projections = append(projections, projection)
	}
	config := cibackend.BackendConfig{Kind: "forgejo", URL: provider.URL, TokenFile: "fixture", AllowHTTP: true}
	backend, err := cibackend.NewHTTP(config, "fixture-provider-token")
	if err != nil {
		t.Fatal(err)
	}
	svc := &service.Service{DB: database}
	svc.CI, err = cibackend.WithBackends(cibackend.Config{Backends: map[string]cibackend.BackendConfig{"builder": config}, Repositories: map[string]cibackend.Binding{repo.FullName: {Backend: "builder", Repository: "ci/project"}}}, map[string]cibackend.Backend{"builder": backend})
	if err != nil {
		t.Fatal(err)
	}
	deps := &rest.Deps{Svc: svc}
	mux := chi.NewRouter()
	mux.Use(middleware.TokenAuth(svc))
	mux.Get("/api/v3/repos/{owner}/{repo}/actions/runs", deps.CI(nil, "runs"))
	mux.Get("/api/v3/repos/{owner}/{repo}/actions/runs/{run_id}", deps.CI(nil, "run"))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	svc.PublicAPIBaseURL = server.URL
	base := "/api/v3/repos/" + repo.FullName + "/actions/runs"
	read := func(path string, output any) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "token fixture-native-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body)
		}
		if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
			t.Fatal(err)
		}
	}
	type runView struct {
		ID          uint64 `json:"id"`
		HeadBranch  string `json:"head_branch"`
		HeadSHA     string `json:"head_sha"`
		ProviderRef string `json:"ags_ci_provider_ref"`
		Pulls       []struct {
			ID     uint   `json:"id"`
			Number int    `json:"number"`
			URL    string `json:"url"`
			Head   struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_requests"`
	}
	type runPage struct {
		Total int       `json:"total_count"`
		Runs  []runView `json:"workflow_runs"`
	}
	var list runPage
	read(base, &list)
	if list.Total != 3 || len(list.Runs) != 3 {
		t.Fatalf("incomplete run inventory: %+v", list)
	}
	for i, number := range []int{1, 2, 1} {
		run, pr := list.Runs[i], prs[number-1]
		if run.HeadBranch != pr.HeadRef || len(run.Pulls) != 1 || run.Pulls[0].Number != number || run.Pulls[0].ID != pr.ID || run.Pulls[0].Head.Ref != pr.HeadRef || run.Pulls[0].Head.SHA != run.HeadSHA || run.ProviderRef != fmt.Sprintf("#%d", 41+number) {
			t.Fatalf("provider PR number escaped as native identity: %+v", run)
		}
		if run.Pulls[0].URL != fmt.Sprintf("%s/api/v3/repos/%s/pulls/%d", server.URL, repo.FullName, number) {
			t.Fatalf("PR URL points outside the native repository: %+v", run)
		}
		var detail runView
		read(fmt.Sprintf("%s/%d", base, run.ID), &detail)
		if detail.HeadBranch != run.HeadBranch || detail.ProviderRef != run.ProviderRef || len(detail.Pulls) != 1 || detail.Pulls[0].Number != number {
			t.Fatalf("list/detail attribution diverged: %+v / %+v", run, detail)
		}
	}
	for _, sha := range []string{currentHead, oldHead} {
		var filtered runPage
		read(base+"?branch="+url.QueryEscape(prs[0].HeadRef)+"&head_sha="+sha, &filtered)
		if filtered.Total != 1 || len(filtered.Runs) != 1 || filtered.Runs[0].HeadSHA != sha || filtered.Runs[0].Pulls[0].Number != 1 {
			t.Fatalf("source branch did not select its exact commit, including historical heads: %+v", filtered)
		}
	}
	var excluded runPage
	read(base+"?exclude_pull_requests=true", &excluded)
	if len(excluded.Runs) != 3 || excluded.Runs[0].HeadBranch != prs[0].HeadRef || len(excluded.Runs[0].Pulls) != 0 {
		t.Fatalf("exclude_pull_requests changed branch attribution: %+v", excluded)
	}
	var excludedDetail runView
	read(fmt.Sprintf("%s/%d?exclude_pull_requests=true", base, list.Runs[0].ID), &excludedDetail)
	if excludedDetail.HeadBranch != prs[0].HeadRef || len(excludedDetail.Pulls) != 0 {
		t.Fatalf("detail ignored exclude_pull_requests: %+v", excludedDetail)
	}
	if err := database.Model(&projections[0]).Update("external_url", "https://another-provider.example.test/ci/project/pulls/42").Error; err != nil {
		t.Fatal(err)
	}
	var unbound runView
	read(fmt.Sprintf("%s/%d", base, list.Runs[0].ID), &unbound)
	if unbound.HeadBranch != "" || len(unbound.Pulls) != 0 || unbound.ProviderRef != "#42" {
		t.Fatalf("foreign-origin projection was trusted: %+v", unbound)
	}
}
