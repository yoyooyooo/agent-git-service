package service

import (
	"context"
	"errors"
	"testing"

	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/gitstore"
)

func projectionMergeFixture(t *testing.T) (*Service, context.Context, db.PullRequest) {
	t.Helper()
	svc, ctx, owner, _ := nativeRunFixture(t)
	store, err := gitstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc.Git = store
	repo, err := svc.CreateRepo(ctx, CreateRepoInput{OwnerLogin: owner.Login, Name: "merge-policy", Private: true, AutoInit: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Git.CreateBranch(ctx, repo.FullName, "feature", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Git.WriteFile(ctx, repo.FullName, "feature", "change.txt", "feature change", []byte("change\n")); err != nil {
		t.Fatal(err)
	}
	pr, err := svc.CreatePR(ctx, CreatePRInput{RepoFullName: repo.FullName, Title: "merge policy", HeadRef: "feature", BaseRef: "main", AuthorLogin: owner.Login})
	if err != nil {
		t.Fatal(err)
	}
	return svc, ctx, pr
}

func TestStandardMergeRequiresAuthorityForEnabledForgejoProjection(t *testing.T) {
	for _, name := range []string{"implicit target", "explicit target without merge authority", "different owner without mapping"} {
		t.Run(name, func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			cfg := forgejointegration.Config{Enabled: true, BaseURL: "http://forgejo.invalid", Token: "fixture-only", AutoPullRequest: true}
			if name == "explicit target without merge authority" {
				cfg.RepoMap = map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {Owner: "fixture", Repo: "project", BaseBranch: "main"}}
			} else if name == "different owner without mapping" {
				cfg.DefaultOwner = "another-owner"
			}
			svc.ForgejoIntegration = forgejointegration.New(cfg, &fakeProjectionClient{}, nil)
			before, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil {
				t.Fatal(err)
			}
			for _, byID := range []bool{false, true} {
				var mergeErr error
				if byID {
					_, mergeErr = svc.MergeStandardPRByID(ctx, pr.ID, "rebase", "", pr.HeadSHA)
				} else {
					_, mergeErr = svc.MergeStandardPR(ctx, pr.Repository.FullName, pr.Number, "rebase", "", pr.HeadSHA)
				}
				if !errors.Is(mergeErr, ErrConflict) {
					t.Fatalf("byID=%t: unconfigured projection merged: %v", byID, mergeErr)
				}
			}
			after, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil || after != before {
				t.Fatalf("rejected merge moved base: before=%s after=%s err=%v", before, after, err)
			}
			var current db.PullRequest
			if err := svc.DB.First(&current, pr.ID).Error; err != nil || current.Merged || current.State != db.StateOpen {
				t.Fatalf("rejected merge changed PR: %+v err=%v", current, err)
			}
		})
	}
}

func TestStandardMergeKeepsNativeModeWithoutForgejoPRProjection(t *testing.T) {
	for _, mode := range []string{"no integration", "integration disabled", "repository disabled", "auto PR disabled", "different owner with auto PR disabled"} {
		t.Run(mode, func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			cfg := forgejointegration.Config{Enabled: true, AutoPullRequest: true}
			disabled := false
			switch mode {
			case "integration disabled":
				cfg.Enabled = false
			case "repository disabled":
				cfg.RepoMap = map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {Enabled: &disabled}}
			case "auto PR disabled":
				cfg.RepoMap = map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {AutoPR: &disabled}}
			case "different owner with auto PR disabled":
				cfg.DefaultOwner = "another-owner"
				cfg.AutoPullRequest = false
			}
			if mode != "no integration" {
				svc.ForgejoIntegration = forgejointegration.New(cfg, &fakeProjectionClient{}, nil)
			}
			merged, err := svc.MergeStandardPR(ctx, pr.Repository.FullName, pr.Number, "rebase", "", pr.HeadSHA)
			if err != nil || !merged.Merged {
				t.Fatalf("native merge rejected: merged=%t err=%v", merged.Merged, err)
			}
		})
	}
}

func TestStandardMergeRequiresLiveWritePermissionBeforeProjectionPolicy(t *testing.T) {
	for _, projected := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "projected"}[projected], func(t *testing.T) {
			svc, ownerCtx, pr := projectionMergeFixture(t)
			reader := db.User{Login: "reader", Type: db.TypeUser, UserKind: db.UserKindHuman, Status: db.UserStatusActive}
			if err := svc.DB.Create(&reader).Error; err != nil {
				t.Fatal(err)
			}
			if err := svc.DB.Create(&db.Collaborator{RepositoryID: pr.RepositoryID, UserID: reader.ID, Permission: "read"}).Error; err != nil {
				t.Fatal(err)
			}
			if projected {
				svc.ForgejoIntegration = forgejointegration.New(forgejointegration.Config{Enabled: true, AutoPullRequest: true}, &fakeProjectionClient{}, nil)
			}
			before, err := svc.Git.HeadSHA(ownerCtx, pr.Repository.FullName, "main")
			if err != nil {
				t.Fatal(err)
			}
			ctx := ContextWithUser(context.Background(), reader)
			_, err = svc.MergeStandardPR(ctx, pr.Repository.FullName, pr.Number, "rebase", "", pr.HeadSHA)
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("read-only collaborator merge was not forbidden: %v", err)
			}
			after, err := svc.Git.HeadSHA(ownerCtx, pr.Repository.FullName, "main")
			if err != nil || after != before {
				t.Fatalf("denied actor moved base: before=%s after=%s err=%v", before, after, err)
			}
		})
	}
}

func TestStandardMergeNativeEnforcesBranchProtection(t *testing.T) {
	for _, rule := range []string{"required review", "required status"} {
		t.Run(rule, func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			protection := db.BranchProtection{RepositoryID: pr.RepositoryID, BranchName: pr.BaseRef, EnforceAdmins: true}
			if rule == "required review" {
				protection.RequiredPullRequestJSON = `{"required_approving_review_count":1}`
			} else {
				protection.RequiredStatusChecksJSON = `{"contexts":["unit"]}`
			}
			if err := svc.DB.Create(&protection).Error; err != nil {
				t.Fatal(err)
			}
			before, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.MergeStandardPR(ctx, pr.Repository.FullName, pr.Number, "rebase", "", pr.HeadSHA); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("unsatisfied branch policy accepted: %v", err)
			}
			after, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil || after != before {
				t.Fatalf("blocked merge moved base: before=%s after=%s err=%v", before, after, err)
			}
		})
	}
}

func TestAutoMergeCannotBypassForgejoAuthority(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing authority", true: "configured provider authority"}[configured], func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			if err := svc.DB.Model(&db.Repository{}).Where("id = ?", pr.RepositoryID).Update("allow_auto_merge", true).Error; err != nil {
				t.Fatal(err)
			}
			cfg := forgejointegration.Config{Enabled: true, AutoPullRequest: true}
			wantError := ErrConflict
			if configured {
				cfg.RepoMap = map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {DelegatedMergeMethod: "fast-forward-only"}}
				wantError = ErrInvalidState
			}
			svc.ForgejoIntegration = forgejointegration.New(cfg, &fakeProjectionClient{}, nil)
			if _, err := svc.SetPRAutoMerge(ctx, pr.ID, SetPRAutoMergeInput{Enabled: true, MergeMethod: "REBASE", ExpectedHeadSHA: pr.HeadSHA}); !errors.Is(err, wantError) {
				t.Fatalf("new provider auto-merge was not rejected: %v", err)
			}
			stored, err := svc.GetPRByID(ctx, pr.ID)
			if err != nil || stored.AutoMerge {
				t.Fatalf("rejected enable changed request: auto=%t err=%v", stored.AutoMerge, err)
			}
			// Model a request recorded before the repository selected provider authority.
			if err := svc.DB.Model(&db.PullRequest{}).Where("id = ?", pr.ID).Updates(map[string]any{
				"auto_merge": true, "auto_merge_method": "REBASE", "auto_merge_expected_head_sha": pr.HeadSHA, "auto_merge_enabled_by_login": pr.Author.Login,
			}).Error; err != nil {
				t.Fatal(err)
			}
			queued, err := svc.GetPRByID(ctx, pr.ID)
			if err != nil {
				t.Fatal(err)
			}
			before, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.tryAutoMergePR(context.Background(), &queued); !errors.Is(err, wantError) {
				t.Fatalf("existing provider auto-merge was not rejected: %v", err)
			}
			svc.ReevaluateAutoMergeForSHA(context.Background(), pr.RepositoryID, pr.HeadSHA)
			after, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil || after != before {
				t.Fatalf("automatic evaluation moved base: before=%s after=%s err=%v", before, after, err)
			}
			stored, err = svc.GetPRByID(ctx, pr.ID)
			if err != nil || stored.Merged || stored.State != db.StateOpen || !stored.AutoMerge {
				t.Fatalf("automatic evaluation changed queued PR: %+v err=%v", stored, err)
			}
			disabled, err := svc.SetPRAutoMerge(ctx, pr.ID, SetPRAutoMergeInput{Enabled: false})
			if err != nil || disabled.AutoMerge {
				t.Fatalf("could not disable provider auto-merge: auto=%t err=%v", disabled.AutoMerge, err)
			}
		})
	}
}

func TestAutoMergeRemainsAvailableWithoutForgejoProjection(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "no integration", true: "disabled repository"}[disabled], func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			if err := svc.DB.Model(&db.Repository{}).Where("id = ?", pr.RepositoryID).Update("allow_auto_merge", true).Error; err != nil {
				t.Fatal(err)
			}
			if disabled {
				enabled := false
				svc.ForgejoIntegration = forgejointegration.New(forgejointegration.Config{Enabled: true, AutoPullRequest: true, RepoMap: map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {Enabled: &enabled}}}, &fakeProjectionClient{}, nil)
			}
			if _, err := svc.SetPRAutoMerge(ctx, pr.ID, SetPRAutoMergeInput{Enabled: true, MergeMethod: "REBASE", ExpectedHeadSHA: pr.HeadSHA}); err != nil {
				t.Fatal(err)
			}
			svc.ReevaluateAutoMergeForSHA(context.Background(), pr.RepositoryID, pr.HeadSHA)
			stored, err := svc.GetPRByID(ctx, pr.ID)
			if err != nil || !stored.Merged || stored.AutoMerge {
				t.Fatalf("native automatic merge did not complete: %+v err=%v", stored, err)
			}
			base, err := svc.Git.HeadSHA(ctx, pr.Repository.FullName, "main")
			if err != nil || base != stored.MergeCommitSHA {
				t.Fatalf("native base did not converge: base=%s merge=%s err=%v", base, stored.MergeCommitSHA, err)
			}
		})
	}
}
