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
	for _, explicit := range []bool{false, true} {
		name := "implicit target"
		if explicit {
			name = "explicit target without merge authority"
		}
		t.Run(name, func(t *testing.T) {
			svc, ctx, pr := projectionMergeFixture(t)
			cfg := forgejointegration.Config{Enabled: true, BaseURL: "http://forgejo.invalid", Token: "fixture-only", AutoPullRequest: true}
			if explicit {
				cfg.RepoMap = map[string]forgejointegration.RepoMapping{pr.Repository.FullName: {Owner: "fixture", Repo: "project", BaseBranch: "main"}}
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
	for _, mode := range []string{"no integration", "integration disabled", "repository disabled", "auto PR disabled"} {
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
