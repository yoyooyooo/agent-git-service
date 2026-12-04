package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/integrations"
	"github.com/ngaut/agent-git-service/internal/onboardingtest"
	"github.com/ngaut/agent-git-service/internal/service"
)

func TestRepositoryOnboardingRepairsExistingMappingAndLoadsDurableEmptyCI(t *testing.T) {
	f := onboardingtest.New(t, true)
	if err := f.Svc.ForgejoIntegration.ValidateMergeAuthorityConfiguration(f.Repo.FullName); err == nil {
		t.Fatal("incomplete mapping allowed native merge")
	}
	initial, err := f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || initial.Ready || !initial.Configured || !initial.Loaded || len(initial.Blockers) != 1 || initial.Blockers[0] != "merge_method_required" {
		t.Fatalf("initial=%+v err=%v", initial, err)
	}
	req := f.Request()
	plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil || plan.Ready || !plan.ProviderReady || !plan.Seeded || len(plan.Blockers) != 0 || len(plan.Changes) != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	before, _ := os.ReadFile(f.ConfigPath)
	if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
		t.Fatal("plan mutated provider")
	}
	req.ExpectedPlan = plan.Fingerprint
	result, err := f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil || !result.Ready || !result.Configured || !result.Loaded || result.SourceSHA != f.SourceSHA {
		t.Fatalf("apply=%+v err=%v", result, err)
	}
	if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
		t.Fatalf("converged restricted provider mutated: writes=%d pushes=%d", writes, pushes)
	}
	after, _ := os.ReadFile(f.ConfigPath)
	if bytes.Equal(before, after) || !bytes.Contains(after, []byte("# preserved operator comment")) {
		t.Fatal("configuration did not persist or comment was lost")
	}
	assertOnboardingRuntime(t, f)
	data, _ := json.Marshal(result)
	for _, value := range []string{"fixture-projection-token", "fixture-operator-token", "fixture-hook-secret", f.ConfigPath, f.SourcePath} {
		if bytes.Contains(data, []byte(value)) {
			t.Fatal("receipt exposed server credential or local path")
		}
	}
	for _, field := range []string{"changes", "blockers", "remaining_steps", "completed_stages"} {
		if bytes.Contains(data, []byte(`"`+field+`":null`)) {
			t.Fatal("null receipt array " + field)
		}
	}
	status, err := f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || !status.Ready || status.Fingerprint != result.Fingerprint {
		t.Fatalf("unstable readback %+v %v", status, err)
	}
	info, _ := os.Stat(f.ConfigPath)
	req = service.RepositoryOnboardingRequest{ExpectedPlan: status.Fingerprint}
	result, err = f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil || !result.Ready {
		t.Fatalf("reapply=%+v err=%v", result, err)
	}
	repeated, _ := os.ReadFile(f.ConfigPath)
	nextInfo, _ := os.Stat(f.ConfigPath)
	if !bytes.Equal(after, repeated) || !info.ModTime().Equal(nextInfo.ModTime()) {
		t.Fatal("converged apply rewrote config")
	}
	f.Reload(t)
	assertOnboardingRuntime(t, f)
	status, err = f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || !status.Ready || status.Fingerprint != result.Fingerprint {
		t.Fatalf("restart diverged: %+v %v", status, err)
	}
}

func assertOnboardingRuntime(t *testing.T, f *onboardingtest.Fixture) {
	t.Helper()
	if err := f.Svc.ForgejoIntegration.ValidateMergeAuthorityConfiguration(f.Repo.FullName); err != nil {
		t.Fatal(err)
	}
	method, ok := f.Svc.ForgejoIntegration.ConfiguredMergeMethod(f.Repo.FullName)
	if !ok || method != "fast-forward-only" || !f.Svc.ForgejoIntegration.FastForwardAckEnabled(f.Repo.FullName) {
		t.Fatal("Forgejo runtime did not load policy")
	}
	selection, err := f.Svc.CISelection(f.Repo.FullName)
	if err != nil || selection.Name != "forgejo" || selection.Binding.Repository != "team/widget" || selection.Binding.RequiredChecks == nil || len(*selection.Binding.RequiredChecks) != 0 {
		t.Fatalf("runtime CI binding %+v %v", selection, err)
	}
}

func TestRepositoryOnboardingCreatesAndSeedsWithLostCreateReadback(t *testing.T) {
	f := onboardingtest.New(t, false)
	f.Provider.UnknownCreate = true
	if err := f.Svc.ForgejoIntegration.ValidateMergeAuthorityConfiguration(f.Repo.FullName); err == nil {
		t.Fatal("unmapped explicit repository allowed native merge")
	}
	initial, err := f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || initial.Configured || initial.Ready || initial.Desired.RequiredChecks != nil {
		t.Fatalf("unconfigured status=%+v %v", initial, err)
	}
	req := f.Request()
	plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil || len(plan.Blockers) > 0 || plan.ProviderReady || plan.Seeded || plan.Fingerprint == "" {
		t.Fatalf("plan=%+v %v", plan, err)
	}
	req.ExpectedPlan = plan.Fingerprint
	result, err := f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil || !result.Ready || !result.ProviderReady || !result.Seeded {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	_, creates, pushes := f.Provider.Counts()
	if creates != 1 || pushes != 1 {
		t.Fatalf("writes replayed or seed skipped: creates=%d pushes=%d", creates, pushes)
	}
	assertOnboardingRuntime(t, f)
}

func TestRepositoryOnboardingRejectsStaleExternalChangesAndPolicyReplacement(t *testing.T) {
	t.Run("external YAML", func(t *testing.T) {
		f := onboardingtest.New(t, true)
		req := f.Request()
		plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(f.ConfigPath)
		raw = append(raw, []byte("\n# external operator edit\n")...)
		if err = os.WriteFile(f.ConfigPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		req.ExpectedPlan = plan.Fingerprint
		if _, err = f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req); !errors.Is(err, integrations.ErrRepositoryConfigurationChanged) {
			t.Fatalf("external edit accepted: %v", err)
		}
		actual, _ := os.ReadFile(f.ConfigPath)
		if !bytes.Equal(raw, actual) {
			t.Fatal("external edits overwritten")
		}
		if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
			t.Fatal("stale apply mutated provider")
		}
	})
	t.Run("stale fingerprint", func(t *testing.T) {
		f := onboardingtest.New(t, true)
		req := f.Request()
		req.ExpectedPlan = strings.Repeat("a", 64)
		if _, err := f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req); !errors.Is(err, service.ErrConflict) {
			t.Fatalf("stale accepted: %v", err)
		}
		if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
			t.Fatal("stale apply mutated provider")
		}
	})
	t.Run("existing CI", func(t *testing.T) {
		f := onboardingtest.New(t, true)
		req := f.Request()
		checks := []string{"new-policy"}
		req.RequiredChecks = &checks
		if _, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req); !errors.Is(err, service.ErrConflict) {
			t.Fatalf("replaced established empty policy: %v", err)
		}
		req = f.Request()
		req.ForgejoRepository = "team/other"
		if _, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req); !errors.Is(err, service.ErrConflict) {
			t.Fatalf("retargeted established mapping: %v", err)
		}
	})
}

func TestRepositoryOnboardingRequiresFreshNativeHumanSiteAdmin(t *testing.T) {
	f := onboardingtest.New(t, true)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"no identity", context.Background(), service.ErrUnauthorized},
		{"delegated", service.ContextWithDelegatedSession(f.Context, db.DelegatedAgentSession{ID: "limited", OperationName: "pr.read"}), service.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.Svc.PlanRepositoryOnboarding(tc.ctx, f.Repo.FullName, f.Request()); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
	for _, update := range []map[string]any{{"site_admin": false}, {"site_admin": true, "user_kind": "agent"}, {"user_kind": db.UserKindHuman, "is_anonymous": true}} {
		if err := f.Svc.DB.Model(&db.User{}).Where("id = ?", f.Actor.ID).Updates(update).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, f.Request()); !errors.Is(err, service.ErrForbidden) {
			t.Fatalf("cached privileged actor reused: %v", err)
		}
	}
	if writes, _, pushes := f.Provider.Counts(); writes != 0 || pushes != 0 {
		t.Fatal("unauthorized provider mutation")
	}
}

func TestRepositoryOnboardingSerializesConcurrentCAS(t *testing.T) {
	f := onboardingtest.New(t, true)
	req := f.Request()
	plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ExpectedPlan = plan.Fingerprint
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, req)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success, stale := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if errors.Is(err, service.ErrConflict) {
			stale++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || stale != 1 {
		t.Fatalf("concurrent CAS success=%d stale=%d", success, stale)
	}
	assertOnboardingRuntime(t, f)
}

func TestRepositoryOnboardingUnmappedStatusWithNativeCIDefaultIsPending(t *testing.T) {
	f := onboardingtest.New(t, false)
	raw, err := os.ReadFile(f.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("default_backend: forgejo"), []byte("default_backend: native"), 1)
	if err = os.WriteFile(f.ConfigPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	f.Reload(t)
	status, err := f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || status.Ready || status.Configured || status.Fingerprint != "" || !strings.Contains(strings.Join(status.Blockers, ","), "forgejo_ci_backend_required") {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	req := f.Request()
	req.CIBackend = "missing"
	if _, err = f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req); !errors.Is(err, service.ErrValidation) {
		t.Fatalf("explicit unknown CI was accepted: %v", err)
	}
	req.CIBackend = "forgejo"
	if plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, req); err != nil || len(plan.Blockers) != 0 || plan.Fingerprint == "" {
		t.Fatalf("explicit configured backend not planned: %+v %v", plan, err)
	}
}

func TestRepositoryOnboardingMissingRepoReturnsErrNotFound(t *testing.T) {
	f := onboardingtest.New(t, false)
	if _, err := f.Svc.PlanRepositoryOnboarding(f.Context, "acme/does-not-exist", f.Request()); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("missing repo err = %v, want ErrNotFound", err)
	}
}

func TestRepositoryOnboardingAllowsPublicRepoWhenConfigured(t *testing.T) {
	f := onboardingtest.New(t, false)
	if err := f.Svc.DB.Model(&db.Repository{}).Where("id = ?", f.Repo.ID).Update("private", false).Error; err != nil {
		t.Fatalf("mark repo public: %v", err)
	}
	// Default private_repos=true without allow_public_repos blocks public repos.
	blocked, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, f.Request())
	if err != nil || !strings.Contains(strings.Join(blocked.Blockers, ","), "native_provider_visibility_policy_conflict") {
		t.Fatalf("expected visibility conflict blocker, got plan=%+v err=%v", blocked, err)
	}
	// Opting into allow_public_repos lets public repos onboard cleanly.
	raw, err := os.ReadFile(f.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("private_repos: true"), []byte("private_repos: true\n  allow_public_repos: true"), 1)
	if err = os.WriteFile(f.ConfigPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	f.Reload(t)
	plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, f.Request())
	if err != nil || len(plan.Blockers) != 0 || plan.Fingerprint == "" || plan.Provider == nil || plan.Provider.Private {
		t.Fatalf("expected public repo plan ready, got plan=%+v err=%v", plan, err)
	}
}

func TestGrantCollaboratorDirectClearsInvitationAndRequiresSiteAdmin(t *testing.T) {
	f := onboardingtest.New(t, false)
	if err := f.Svc.DB.AutoMigrate(&db.RepositoryInvitation{}, &db.Collaborator{}, &db.OutsideCollaborator{}); err != nil {
		t.Fatalf("migrate collaborator tables: %v", err)
	}
	member := db.User{Login: "teammate", Type: db.TypeUser, UserKind: db.UserKindHuman, Status: "active"}
	if err := f.Svc.DB.Create(&member).Error; err != nil {
		t.Fatalf("create teammate: %v", err)
	}
	inv := db.RepositoryInvitation{
		RepositoryID: f.Repo.ID,
		InviteeID:    member.ID,
		InviterID:    f.Repo.OwnerID,
		Permissions:  "admin",
	}
	if err := f.Svc.CreateInvitation(f.Context, &inv); err != nil {
		t.Fatalf("create invitation: %v", err)
	}
	// Non-site-admin cannot call direct grant.
	memberCtx := service.ContextWithUser(context.Background(), member)
	if _, err := f.Svc.GrantCollaboratorDirect(memberCtx, f.Repo.FullName, member.Login, "admin"); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("non-admin direct grant err = %v, want ErrForbidden", err)
	}
	// Fresh native human site admin grants directly and clears pending invitation.
	res, err := f.Svc.GrantCollaboratorDirect(f.Context, f.Repo.FullName, member.Login, "admin")
	if err != nil || !res.Granted || res.Username != member.Login || res.Permission != "admin" {
		t.Fatalf("direct grant failed: res=%+v err=%v", res, err)
	}
	isCollab, err := f.Svc.IsCollaborator(f.Context, f.Repo.ID, member.ID)
	if err != nil || !isCollab {
		t.Fatalf("expected active collaborator after direct grant: isCollab=%v err=%v", isCollab, err)
	}
	var pendingCount int64
	if err := f.Svc.DB.Model(&db.RepositoryInvitation{}).Where("repository_id = ? AND invitee_id = ?", f.Repo.ID, member.ID).Count(&pendingCount).Error; err != nil || pendingCount != 0 {
		t.Fatalf("expected pending invitation cleared, count=%d err=%v", pendingCount, err)
	}
}
