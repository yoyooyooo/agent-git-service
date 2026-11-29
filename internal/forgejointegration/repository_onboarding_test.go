package forgejointegration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type onboardingProvider struct {
	repo                       *RepositoryOnboardingState
	grant, protection, hook    bool
	labels                     map[string]bool
	mutations, creates         int
	createUnknown, denyRead    bool
	repoReads, driftOnRepoRead int
	projectionLogin            string
	replaceOnHook              bool
	pushDisabled               bool
}

func (f *onboardingProvider) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/api/v1/repos/team/widget"
		if r.Method != http.MethodGet {
			f.mutations++
		}
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case prefix:
				f.repoReads++
				if f.driftOnRepoRead > 0 && f.repoReads == f.driftOnRepoRead {
					f.grant = false
				}
				if f.denyRead {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if f.repo == nil {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(f.repo)
			case "/api/v1/orgs/team":
				w.WriteHeader(http.StatusNotFound)
			case "/api/v1/user":
				login := f.projectionLogin
				if login == "" {
					login = "operator"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 13, "login": login, "is_admin": true})
			case "/api/v1/users/team":
				_ = json.NewEncoder(w).Encode(map[string]any{"login": "team"})
			case prefix + "/collaborators/ags-bot/permission":
				if !f.grant {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"permission": "write"})
			case prefix + "/branch_protections/main":
				if !f.protection {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"enable_push": !f.pushDisabled, "enable_force_push": false})
			case prefix + "/labels":
				labels := []map[string]string{}
				for name := range f.labels {
					labels = append(labels, map[string]string{"name": name})
				}
				_ = json.NewEncoder(w).Encode(labels)
			case prefix + "/hooks":
				hooks := []map[string]any{}
				if f.hook {
					hooks = append(hooks, map[string]any{"id": 9, "active": true, "events": []string{"pull_request", "issues", "delete"}, "config": map[string]string{"url": "https://primary.example.test/hook"}})
				}
				_ = json.NewEncoder(w).Encode(hooks)
			default:
				t.Errorf("unexpected GET %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/admin/users/team/repos":
			f.creates++
			if body["name"] != "widget" || body["private"] != true || body["auto_init"] != false || body["default_branch"] != "main" {
				t.Errorf("unexpected create body %#v", body)
			}
			actions := false
			f.repo = &RepositoryOnboardingState{ID: 42, FullName: "team/widget", Private: true, DefaultBranch: "main", Empty: true, HasActions: &actions}
			if f.createUnknown {
				w.WriteHeader(http.StatusInternalServerError)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		case "PUT " + prefix + "/collaborators/ags-bot":
			if body["permission"] != "write" {
				t.Error("unexpected grant")
			}
			f.grant = true
		case "PATCH " + prefix:
			if body["has_actions"] != true {
				t.Error("unexpected repository update")
			}
			enabled := true
			f.repo.HasActions = &enabled
		case "POST " + prefix + "/branch_protections":
			if body["branch_name"] != "main" || body["enable_force_push"] != false {
				t.Error("unexpected protection")
			}
			f.protection = true
		case "POST " + prefix + "/labels":
			name, _ := body["name"].(string)
			f.labels[name] = true
		case "POST " + prefix + "/hooks":
			f.hook = true
			if f.replaceOnHook {
				f.repo.ID = 99
			}
		default:
			t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestRepositoryOnboardingRefusesExpandedPlanBeforeMutation(t *testing.T) {
	f := &onboardingProvider{repo: &RepositoryOnboardingState{ID: 42, FullName: "team/widget", Private: true, DefaultBranch: "main", Empty: true}, grant: true, protection: true, hook: true}
	o, _ := onboardingFixture(t, f)
	for _, label := range authorityWorkflowLabels {
		f.labels[label] = true
	}
	plan, err := o.Plan(context.Background(), "source/widget")
	if err != nil || !plan.ProviderReady {
		t.Fatalf("plan=%#v err=%v", plan, err)
	}
	f.driftOnRepoRead = f.repoReads + 3
	if _, err = o.Apply(context.Background(), "source/widget", plan.Fingerprint); err == nil || f.mutations != 0 {
		t.Fatalf("expanded plan accepted: err=%v mutations=%d", err, f.mutations)
	}
}

func onboardingFixture(t *testing.T, f *onboardingProvider) (*RepositoryOnboarding, *httptest.Server) {
	t.Helper()
	f.labels = map[string]bool{}
	server := httptest.NewServer(f.handler(t))
	t.Cleanup(server.Close)
	cfg := Config{Enabled: true, BaseURL: server.URL, Token: "test-operator", PrivateRepos: true, AuthorityPolicyEnabled: true, WebhookURL: "https://primary.example.test/hook", WebhookSecret: "test-hook-secret", IntegrationBot: "ags-bot", RepoMap: map[string]RepoMapping{"source/widget": {Owner: "team", Repo: "widget", BaseBranch: "main", DelegatedMergeMethod: "fast-forward-only"}}}
	return NewRepositoryOnboarding(cfg, RepositoryOnboardingOptions{}), server
}

func TestRepositoryOnboardingPreservesDisabledPushPolicy(t *testing.T) {
	f := &onboardingProvider{repo: &RepositoryOnboardingState{ID: 42, FullName: "team/widget", Private: true, DefaultBranch: "main", Empty: true}, grant: true, protection: true, hook: true, pushDisabled: true}
	o, _ := onboardingFixture(t, f)
	for _, label := range authorityWorkflowLabels {
		f.labels[label] = true
	}
	plan, err := o.Plan(context.Background(), "source/widget")
	if err != nil || plan.ProviderReady || len(plan.Blockers) != 1 || plan.Blockers[0] != "existing_push_policy_requires_operator_review" {
		t.Fatalf("disabled push falsely ready: %+v %v", plan, err)
	}
	if _, err = o.Apply(context.Background(), "source/widget", plan.Fingerprint); err == nil || f.mutations != 0 {
		t.Fatalf("disabled push policy was changed: %v writes=%d", err, f.mutations)
	}
}

func TestRepositoryOnboardingRejectsReplacementAtFinalReadback(t *testing.T) {
	f := &onboardingProvider{replaceOnHook: true}
	o, _ := onboardingFixture(t, f)
	plan, err := o.Plan(context.Background(), "source/widget")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = o.Apply(context.Background(), "source/widget", plan.Fingerprint); err == nil {
		t.Fatal("replacement repository accepted as onboarding result")
	}
}

func TestRepositoryOnboardingEnablesActionsOnlyWhenSelected(t *testing.T) {
	f := &onboardingProvider{}
	o, _ := onboardingFixture(t, f)
	o.requireActions = true
	plan, err := o.Plan(context.Background(), "source/widget")
	if err != nil {
		t.Fatal(err)
	}
	result, err := o.Apply(context.Background(), "source/widget", plan.Fingerprint)
	if err != nil || !result.Plan.ProviderReady || f.repo.HasActions == nil || !*f.repo.HasActions {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestRepositoryOnboardingCreatesAndConvergesIdempotently(t *testing.T) {
	f := &onboardingProvider{}
	o, _ := onboardingFixture(t, f)
	ctx := context.Background()
	plan, err := o.Plan(ctx, "source/widget")
	if err != nil || plan.Repository != nil || plan.ProviderReady || f.mutations != 0 {
		t.Fatalf("plan=%#v err=%v writes=%d", plan, err, f.mutations)
	}
	result, err := o.Apply(ctx, "source/widget", plan.Fingerprint)
	if err != nil || !result.Plan.ProviderReady || f.creates != 1 || !f.grant {
		t.Fatalf("apply=%#v err=%v creates=%d grant=%v", result, err, f.creates, f.grant)
	}
	writes := f.mutations
	verified, err := o.Verify(ctx, "source/widget")
	if err != nil {
		t.Fatal(err)
	}
	_, err = o.Apply(ctx, "source/widget", verified.Fingerprint)
	if err != nil || f.mutations != writes {
		t.Fatalf("repeat err=%v writes %d -> %d", err, writes, f.mutations)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), "test-operator") || strings.Contains(string(encoded), "test-hook-secret") {
		t.Fatal("receipt contained credential")
	}
	if len(result.Plan.RemainingSteps) != 3 {
		t.Fatal("bootstrap must retain ref/runtime/CI gates")
	}
}

func TestRepositoryOnboardingReadbackAfterUnknownCreateDoesNotReplay(t *testing.T) {
	f := &onboardingProvider{createUnknown: true}
	o, _ := onboardingFixture(t, f)
	plan, err := o.Plan(context.Background(), "source/widget")
	if err != nil {
		t.Fatal(err)
	}
	result, err := o.Apply(context.Background(), "source/widget", plan.Fingerprint)
	if err != nil || !result.Plan.ProviderReady || f.creates != 1 {
		t.Fatalf("result=%#v err=%v creates=%d", result, err, f.creates)
	}
}

func TestRepositoryOnboardingRefusesStalePlanAndPolicyConflicts(t *testing.T) {
	f := &onboardingProvider{}
	o, _ := onboardingFixture(t, f)
	ctx := context.Background()
	plan, err := o.Plan(ctx, "source/widget")
	if err != nil {
		t.Fatal(err)
	}
	f.repo = &RepositoryOnboardingState{ID: 9, FullName: "team/widget", Private: false, DefaultBranch: "main", Empty: true}
	if _, err = o.Apply(ctx, "source/widget", plan.Fingerprint); err == nil || f.mutations != 0 {
		t.Fatalf("stale plan err=%v writes=%d", err, f.mutations)
	}
	plan, err = o.Plan(ctx, "source/widget")
	if err != nil || len(plan.Blockers) != 1 {
		t.Fatalf("plan=%#v err=%v", plan, err)
	}
	if _, err = o.Apply(ctx, "source/widget", plan.Fingerprint); err == nil || f.mutations != 0 {
		t.Fatalf("visibility conflict err=%v writes=%d", err, f.mutations)
	}
	f.repo.Private = true
	f.repo.DefaultBranch = "elsewhere"
	plan, err = o.Plan(ctx, "source/widget")
	if err != nil || len(plan.Blockers) != 1 {
		t.Fatalf("base plan=%#v err=%v", plan, err)
	}
	if _, err = o.Apply(ctx, "source/widget", plan.Fingerprint); err == nil || f.mutations != 0 {
		t.Fatalf("base conflict err=%v writes=%d", err, f.mutations)
	}
}

func TestRepositoryOnboardingDenialIsNotMissingAndMappingIsMandatory(t *testing.T) {
	f := &onboardingProvider{denyRead: true}
	o, _ := onboardingFixture(t, f)
	if _, err := o.Plan(context.Background(), "source/widget"); err == nil || f.mutations != 0 {
		t.Fatalf("denial err=%v writes=%d", err, f.mutations)
	}
	if _, err := o.Plan(context.Background(), "source/other"); err == nil {
		t.Fatal("implicit mapping accepted")
	}
	m := o.integration.cfg.RepoMap["source/widget"]
	m.DelegatedMergeMethod = ""
	o.integration.cfg.RepoMap["source/widget"] = m
	if _, err := o.Plan(context.Background(), "source/widget"); err == nil {
		t.Fatal("missing merge policy accepted")
	}
}
