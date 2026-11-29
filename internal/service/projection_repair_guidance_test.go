package service

import (
	"context"
	"strings"
	"testing"

	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
)

func TestProjectionRepairGuidanceUsesFailureAndCurrentPRState(t *testing.T) {
	svc := setupProjectionStateService(t)
	var repo db.Repository
	if err := svc.DB.First(&repo, "full_name = ?", "example-owner/demo").Error; err != nil {
		t.Fatal(err)
	}
	pr := db.PullRequest{RepositoryID: repo.ID, Number: 1, State: db.StateOpen, HeadRef: "feature", BaseRef: "main", HeadSHA: strings.Repeat("a", 40)}
	if err := svc.DB.Create(&pr).Error; err != nil {
		t.Fatal(err)
	}
	job := db.PullRequestProjectionJob{PullRequestID: pr.ID, RepositoryID: repo.ID, Provider: ProjectionProviderForgejo, Trigger: ForgejoProjectionTriggerPullRequest, RepoFullName: repo.FullName, AGSPRNumber: pr.Number, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef, HeadSHA: pr.HeadSHA, Phase: ForgejoProjectionPhaseFailedTerminal, Attempt: 3}
	if err := svc.DB.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, failure, state, trigger, want string
		merged                              bool
	}{
		{"permission", forgejointegration.ProjectionFailurePermissionDenied, db.StateOpen, ForgejoProjectionTriggerPullRequest, "operator_repair_provider_access", false},
		{"authentication", forgejointegration.ProjectionFailureAuthFailed, db.StateOpen, ForgejoProjectionTriggerPullRequest, "operator_repair_provider_access", false},
		{"protection", forgejointegration.ProjectionFailureProtectedBranch, db.StateOpen, ForgejoProjectionTriggerPullRequest, "operator_repair_provider_access", false},
		{"repository missing", forgejointegration.ProjectionFailureRepoMissing, db.StateOpen, ForgejoProjectionTriggerPullRequest, "operator_complete_repository_onboarding", false},
		{"head drift", forgejointegration.ProjectionFailureSHADrift, db.StateOpen, ForgejoProjectionTriggerPullRequest, "call_projection_authority_repair_after_drift_inspection", false},
		{"non-fast-forward", forgejointegration.ProjectionFailureNonFastForward, db.StateOpen, ForgejoProjectionTriggerPullRequest, "call_projection_authority_repair_after_drift_inspection", false},
		{"rebase action", forgejointegration.ProjectionFailureSHADrift, db.StateOpen, ForgejoProjectionTriggerActionRebase, "inspect_terminal_rebase_action", false},
		{"unknown failure", forgejointegration.ProjectionFailureUnknown, db.StateOpen, ForgejoProjectionTriggerPullRequest, "inspect_terminal_projection_failure", false},
		{"closed PR", forgejointegration.ProjectionFailureSHADrift, db.StateClosed, ForgejoProjectionTriggerPullRequest, "inspect_closed_pull_request_projection_history", false},
		{"merged PR", forgejointegration.ProjectionFailurePermissionDenied, db.StateClosed, ForgejoProjectionTriggerPullRequest, "inspect_merged_pull_request_projection_history", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.DB.Model(&pr).Updates(map[string]any{"state": tc.state, "merged": tc.merged}).Error; err != nil {
				t.Fatal(err)
			}
			if err := svc.DB.Model(&job).Updates(map[string]any{"last_error_type": tc.failure, "trigger": tc.trigger}).Error; err != nil {
				t.Fatal(err)
			}
			one, found, err := svc.PullRequestProjectionJob(context.Background(), pr.ID)
			if err != nil || !found || one.NextRepairAction != tc.want {
				t.Fatalf("PR readback: found=%t action=%s want=%s err=%v", found, one.NextRepairAction, tc.want, err)
			}
			all, err := svc.GetProjectionStatus(context.Background(), repo.FullName)
			if err != nil || len(all.Jobs) != 1 {
				t.Fatalf("repository readback: jobs=%d err=%v", len(all.Jobs), err)
			}
			if got := all.Jobs[0]; got.NextRepairAction != tc.want || got.Phase != ForgejoProjectionPhaseFailedTerminal || got.Attempt != 3 || got.LastErrorType != tc.failure {
				t.Fatalf("readback changed history or suggested wrong repair: %+v", got)
			}
		})
	}
}
