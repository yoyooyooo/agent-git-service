package service

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/githubintegration"
	"github.com/ngaut/agent-git-service/internal/gitlabintegration"
	"github.com/ngaut/agent-git-service/internal/gitstore"
	"gorm.io/gorm"
)

type recordingOutboundDispatcher struct {
	calls []OutboundDispatchCall
}

func (d *recordingOutboundDispatcher) DispatchOutbound(_ context.Context, call OutboundDispatchCall) OutboundDeliveryResult {
	d.calls = append(d.calls, call)
	return OutboundDeliveryResult{Delivered: true, HTTPStatus: 200}
}

func setupProjectionLifecycleSQLiteService(t *testing.T) *Service {
	t.Helper()
	svc := setupProjectionStateService(t)
	if err := svc.DB.AutoMigrate(&db.OutboundDelivery{}); err != nil {
		t.Fatalf("migrate OutboundDelivery: %v", err)
	}
	return svc
}

func TestOutboundEnqueueIdempotencyDoesNotBurnSQLiteSequence(t *testing.T) {
	svc := setupProjectionLifecycleSQLiteService(t)
	ctx := context.Background()
	intent := OutboundDeliveryIntent{
		EventType:      OutboundEventProjectionDrift,
		TargetName:     "frontend_alerts",
		TargetType:     OutboundTargetTypeFeishuWebhook,
		SubjectType:    "projection_ref",
		SubjectKey:     "forgejo:ux/demo:active:g1:refs/heads/main",
		IdempotencyKey: "projection_drift:forgejo:active:ux/demo:refs/heads/main:g1:deadbeefcafebabe:frontend_alerts",
		PayloadVersion: "projection_drift_text_v2",
		PayloadJSON:    `{"text":"drift"}`,
		RepoFullName:   "ux/demo",
	}
	first, created, err := svc.EnqueueOutboundDelivery(ctx, intent)
	if err != nil || !created || first.ID != 1 {
		t.Fatalf("first enqueue: row=%#v created=%v err=%v", first, created, err)
	}
	for i := 0; i < 25; i++ {
		again, wasCreated, err := svc.EnqueueOutboundDelivery(ctx, intent)
		if err != nil || wasCreated || again.ID != first.ID {
			t.Fatalf("repeat enqueue %d: row=%#v created=%v err=%v", i, again, wasCreated, err)
		}
	}
	next, created, err := svc.EnqueueOutboundDelivery(ctx, OutboundDeliveryIntent{
		EventType:      OutboundEventProjectionDrift,
		TargetName:     "frontend_alerts",
		TargetType:     OutboundTargetTypeFeishuWebhook,
		SubjectType:    "projection_ref",
		SubjectKey:     "forgejo:ux/demo:active:g1:refs/heads/other",
		IdempotencyKey: "projection_drift:forgejo:active:ux/demo:refs/heads/other:g1:1122334455667788:frontend_alerts",
		PayloadVersion: "projection_drift_text_v2",
		PayloadJSON:    `{"text":"drift-2"}`,
		RepoFullName:   "ux/demo",
	})
	if err != nil || !created {
		t.Fatalf("second distinct enqueue: row=%#v created=%v err=%v", next, created, err)
	}
	if next.ID != 2 {
		t.Fatalf("expected zero sequence burn across 25 duplicate enqueues (next.ID=2), got next.ID=%d", next.ID)
	}
}

func TestGCOutboundDeliveriesRetainsActiveProjectionDriftUntilResolved(t *testing.T) {
	svc := setupProjectionLifecycleSQLiteService(t)
	dispatcher := &recordingOutboundDispatcher{}
	svc.OutboundDispatcher = dispatcher
	svc.OutboundEventTargets = map[string][]OutboundTarget{
		OutboundEventProjectionDrift: {{Name: "frontend_alerts", Type: OutboundTargetTypeFeishuWebhook}},
	}
	ctx := context.Background()

	projectionErr := &forgejointegration.ProjectionError{
		Type:         forgejointegration.ProjectionFailureSHADrift,
		Repo:         "example-owner/demo",
		TargetRepo:   "example-owner/demo",
		Ref:          "refs/heads/main",
		Branch:       "main",
		ExpectedSHA:  "1111111111111111111111111111111111111111",
		ActualSHA:    "2222222222222222222222222222222222222222",
		ErrorSummary: "Forgejo ref SHA differs from AGS authoritative ref",
	}
	if err := svc.RecordForgejoProjectionFailure(ctx, "example-owner/demo", nil, projectionErr); err != nil {
		t.Fatalf("record drift: %v", err)
	}
	notes, err := svc.ListProjectionDriftNotifications(ctx, time.Hour, 0, 10)
	if err != nil || len(notes) != 1 {
		t.Fatalf("list notifications: notes=%#v err=%v", notes, err)
	}
	if err := svc.NotifyProjectionDrift(ctx, notes[0]); err != nil {
		t.Fatalf("notify active drift: %v", err)
	}
	if err := svc.MarkProjectionDriftNotified(ctx, notes[0].StateID, time.Now().UTC()); err != nil {
		t.Fatalf("mark active drift notified: %v", err)
	}
	if len(dispatcher.calls) != 1 {
		t.Fatalf("expected 1 dispatch call, got %d", len(dispatcher.calls))
	}

	unrelated, _, err := svc.EnqueueOutboundDelivery(ctx, OutboundDeliveryIntent{
		EventType:      OutboundEventPullRequestMerged,
		TargetName:     "frontend_alerts",
		TargetType:     OutboundTargetTypeFeishuWebhook,
		IdempotencyKey: "pr-merged-old-row",
		PayloadVersion: "v1",
		PayloadJSON:    `{"text":"merged"}`,
		RepoFullName:   "example-owner/demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.DeliverOutboundDeliveryNow(ctx, unrelated.ID); err != nil {
		t.Fatal(err)
	}

	thirtyDaysAgo := time.Now().UTC().Add(-30 * 24 * time.Hour)
	if err := svc.DB.Model(&db.OutboundDelivery{}).Where("1 = 1").UpdateColumn("updated_at", thirtyDaysAgo).Error; err != nil {
		t.Fatal(err)
	}

	// Limit=1 tests that protected active rows do not head-of-line-block GC of eligible rows behind them.
	deleted, err := svc.GCOutboundDeliveries(ctx, OutboundDeliveryGCRetention{
		Delivered:  14 * 24 * time.Hour,
		DeadLetter: 30 * 24 * time.Hour,
		Limit:      1,
	})
	if err != nil {
		t.Fatalf("GCOutboundDeliveries while active: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 unrelated row deleted (no head-of-line block), got %d", deleted)
	}

	// Re-running NotifyProjectionDrift after >14d must NOT re-emit a zombie alert!
	if err := svc.NotifyProjectionDrift(ctx, notes[0]); err != nil {
		t.Fatalf("re-notify active drift after 30d: %v", err)
	}
	if len(dispatcher.calls) != 2 { // 1 active drift + 1 unrelated PR merge
		t.Fatalf("expected zero zombie alert resurrection after 30d GC, got %d total calls", len(dispatcher.calls))
	}

	// Updating the active drift summary creates a new fact key; the superseded fact key becomes GC-eligible.
	updatedErr := *projectionErr
	updatedErr.ActualSHA = "3333333333333333333333333333333333333333"
	if err := svc.RecordForgejoProjectionFailure(ctx, "example-owner/demo", nil, &updatedErr); err != nil {
		t.Fatal(err)
	}
	notes, err = svc.ListProjectionDriftNotifications(ctx, 0, 0, 10)
	if err != nil || len(notes) != 1 {
		t.Fatalf("list updated drift: %#v %v", notes, err)
	}
	if err := svc.NotifyProjectionDrift(ctx, notes[0]); err != nil {
		t.Fatal(err)
	}
	if err := svc.MarkProjectionDriftNotified(ctx, notes[0].StateID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := svc.DB.Model(&db.OutboundDelivery{}).Where("1 = 1").UpdateColumn("updated_at", thirtyDaysAgo).Error; err != nil {
		t.Fatal(err)
	}
	deletedSuperseded, err := svc.GCOutboundDeliveries(ctx, DefaultOutboundDeliveryGCRetention())
	if err != nil || deletedSuperseded != 1 {
		t.Fatalf("expected superseded fact row to be GC'd (1), got deleted=%d err=%v", deletedSuperseded, err)
	}
	var remainingActive int64
	if err := svc.DB.Model(&db.OutboundDelivery{}).Count(&remainingActive).Error; err != nil || remainingActive != 1 {
		t.Fatalf("expected bounded 1 retained active row, got %d (err=%v)", remainingActive, err)
	}

	// Once resolved, the drift row's delivered notice becomes eligible for GC after retention.
	if err := svc.ResolveProjectionRefState(ctx, "example-owner/demo", ProjectionProviderForgejo, "refs/heads/main", updatedErr.ExpectedSHA, updatedErr.ExpectedSHA, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := svc.DB.Model(&db.OutboundDelivery{}).Where("1 = 1").UpdateColumn("updated_at", thirtyDaysAgo).Error; err != nil {
		t.Fatal(err)
	}
	deletedAfterResolve, err := svc.GCOutboundDeliveries(ctx, DefaultOutboundDeliveryGCRetention())
	if err != nil || deletedAfterResolve != 2 { // active g1 notice + resolved g1 notice
		t.Fatalf("expected both active+resolved notices to GC after resolution, got deleted=%d err=%v", deletedAfterResolve, err)
	}
}

func TestProjectionDriftRepoAllowlistFiltersUnmatchedReposWithoutStarvingLimit(t *testing.T) {
	svc := setupProjectionLifecycleSQLiteService(t)
	dispatcher := &recordingOutboundDispatcher{}
	svc.OutboundDispatcher = dispatcher
	svc.OutboundEventTargets = map[string][]OutboundTarget{
		OutboundEventProjectionDrift: {{Name: "frontend_alerts", Type: OutboundTargetTypeFeishuWebhook}},
	}
	svc.OutboundEventRepos = map[string][]string{
		OutboundEventProjectionDrift: {"ux/*"},
	}
	ctx := context.Background()

	var otherOwner db.User
	otherOwner = db.User{Login: "other-team", Type: "User"}
	if err := svc.DB.Create(&otherOwner).Error; err != nil {
		t.Fatal(err)
	}
	uxOwner := db.User{Login: "ux", Type: "User"}
	if err := svc.DB.Create(&uxOwner).Error; err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("service-%02d", i)
		full := "other-team/" + name
		repo := db.Repository{OwnerID: otherOwner.ID, Name: name, FullName: full, DefaultBranch: "main"}
		if err := svc.DB.Create(&repo).Error; err != nil {
			t.Fatal(err)
		}
		pe := &forgejointegration.ProjectionError{
			Type: forgejointegration.ProjectionFailureSHADrift, Repo: full, TargetRepo: full,
			Ref: "refs/heads/main", Branch: "main", ExpectedSHA: "aaaa", ActualSHA: "bbbb", ErrorSummary: "drift",
		}
		if err := svc.RecordForgejoProjectionFailureWithAlert(ctx, full, nil, pe, ProjectionFailureAlertMetadata{}); err != nil {
			t.Fatalf("RecordForgejoProjectionFailureWithAlert(%s): %v", full, err)
		}
	}
	if len(dispatcher.calls) != 0 {
		t.Fatalf("expected 0 outbound calls for non-ux repos, got %d", len(dispatcher.calls))
	}

	uxRepo := db.Repository{OwnerID: uxOwner.ID, Name: "shipping-web", FullName: "ux/shipping-web", DefaultBranch: "main"}
	if err := svc.DB.Create(&uxRepo).Error; err != nil {
		t.Fatal(err)
	}
	uxErr := &forgejointegration.ProjectionError{
		Type: forgejointegration.ProjectionFailureSHADrift, Repo: uxRepo.FullName, TargetRepo: uxRepo.FullName,
		Ref: "refs/heads/main", Branch: "main", ExpectedSHA: "cccc", ActualSHA: "dddd", ErrorSummary: "ux drift",
	}
	if err := svc.RecordForgejoProjectionFailure(ctx, uxRepo.FullName, nil, uxErr); err != nil {
		t.Fatal(err)
	}

	rows, err := svc.ListProjectionDriftNotifications(ctx, time.Hour, 0, 5)
	if err != nil {
		t.Fatalf("ListProjectionDriftNotifications: %v", err)
	}
	if len(rows) != 1 || rows[0].RepoFullName != "ux/shipping-web" {
		t.Fatalf("expected ux/shipping-web not to be starved by 60 older other-team rows, got %#v", rows)
	}
}

func TestScanMirrorProjectionDriftResolvesExcludedConvergedAndDeletedRefs(t *testing.T) {
	svc := setupProjectionLifecycleSQLiteService(t)
	ctx := context.Background()
	store, err := gitstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(ctx, "example-owner/demo", "main", true); err != nil {
		t.Fatal(err)
	}
	svc.Git = store
	agsPath, err := store.GetRepoPath(ctx, "example-owner/demo")
	if err != nil {
		t.Fatal(err)
	}
	mainSHA, err := store.HeadSHA(ctx, "example-owner/demo", "main")
	if err != nil {
		t.Fatal(err)
	}
	runProjectionGit(t, agsPath, "update-ref", "refs/heads/feat/converged", mainSHA)
	runProjectionGit(t, agsPath, "update-ref", "refs/heads/sync/upstream-resolve/conflict-1", mainSHA)
	tree := strings.TrimSpace(runProjectionGit(t, agsPath, "rev-parse", mainSHA+"^{tree}"))
	otherSHA := strings.TrimSpace(runProjectionGit(t, agsPath, "commit-tree", tree, "-m", "diverged"))
	runProjectionGit(t, agsPath, "update-ref", "refs/heads/feat/still-drifted", mainSHA)

	remoteParent := t.TempDir()
	remoteBare := filepath.Join(remoteParent, "example-owner", "demo.git")
	runProjectionGit(t, remoteParent, "init", "--bare", remoteBare)
	runProjectionGit(t, agsPath, "push", remoteBare,
		mainSHA+":refs/heads/main",
		mainSHA+":refs/heads/feat/converged",
		otherSHA+":refs/heads/feat/still-drifted",
	)

	svc.GitLabIntegration = gitlabintegration.New(gitlabintegration.Config{
		Enabled:              true,
		BaseURL:              "file://" + remoteParent,
		Token:                "test-token",
		MergeAuthority:       "forgejo",
		MirrorBranchExcludes: []string{"sync/upstream-resolve/*"},
		Repos: map[string]gitlabintegration.RepoMapping{
			"example-owner/demo": {ProjectPath: "example-owner/demo", TargetBranch: "main"},
		},
	}, nil)

	for _, ref := range []string{
		"refs/heads/sync/upstream-resolve/conflict-1",
		"refs/heads/feat/converged",
		"refs/heads/feat/deleted-both",
		"refs/heads/feat/still-drifted",
	} {
		if err := svc.RecordGitLabProjectionFailure(ctx, "example-owner/demo", ForgejoRefChange{Ref: ref, After: mainSHA}, fmt.Errorf("cannot lock ref %s", ref)); err != nil {
			t.Fatal(err)
		}
	}

	// Excluded branch should also be suppressed from ListProjectionDriftNotifications immediately.
	candidates, err := svc.ListProjectionDriftNotifications(ctx, time.Hour, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range candidates {
		if strings.Contains(c.Ref, "sync/upstream-resolve/") {
			t.Fatalf("excluded mirror branch leaked into notifications: %#v", c)
		}
	}

	resolvedCount, err := svc.ScanMirrorProjectionDrift(ctx, 10)
	if err != nil {
		t.Fatalf("ScanMirrorProjectionDrift: %v", err)
	}
	if resolvedCount != 3 {
		t.Fatalf("expected 3 resolved refs (excluded + converged + both-deleted), got %d", resolvedCount)
	}

	var states []db.ProjectionRefState
	if err := svc.DB.Order("ref").Find(&states).Error; err != nil {
		t.Fatal(err)
	}
	gotStatus := map[string]string{}
	for _, st := range states {
		gotStatus[st.Ref] = st.Status
	}
	if gotStatus["refs/heads/sync/upstream-resolve/conflict-1"] != ProjectionStatusResolved ||
		gotStatus["refs/heads/feat/converged"] != ProjectionStatusResolved ||
		gotStatus["refs/heads/feat/deleted-both"] != ProjectionStatusResolved ||
		gotStatus["refs/heads/feat/still-drifted"] != ProjectionStatusActive {
		t.Fatalf("unexpected mirror drift states after scan: %#v", gotStatus)
	}
}

func TestActivePRIntegrityClosesOrphanProviderPRAndHonorsSupersededMergedPR(t *testing.T) {
	t.Run("closed-unmerged-ags-pr-closes-open-forgejo-pr", func(t *testing.T) {
		svc, pr, projection, client := setupProjectionAlertLifecycle(t, db.StateClosed, false)
		openRow := client.rows[0]
		openRow.State = db.StateOpen
		openRow.Merged = false
		client.rows[0], client.exactRows[42] = openRow, openRow
		if err := svc.DB.Model(&projection).Update("state", ProjectionStateOpen).Error; err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err := svc.recordPullRequestIntegrityFailure(ctx, "example-owner/demo", pullRequestProjectionIntegrityRef(pr.Number), pr,
			forgejointegration.ProjectionFailurePullRequestStateDrift, pr.HeadSHA, openRow.HeadSHA, "state drift", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		recorded, err := svc.scanForgejoActivePullRequestIntegrity(ctx, "example-owner/demo")
		if err != nil || recorded != 0 {
			t.Fatalf("expected active scan to close orphan Forgejo PR and resolve drift, got recorded=%d err=%v", recorded, err)
		}
		var state db.ProjectionRefState
		if err := svc.DB.Where("ref = ?", pullRequestProjectionIntegrityRef(pr.Number)).First(&state).Error; err != nil {
			t.Fatal(err)
		}
		if state.Status != ProjectionStatusResolved {
			t.Fatalf("expected projection state resolved, got %s", state.Status)
		}
	})

	t.Run("superseded-merged-pr-suppresses-historical-merge-sha-mismatch", func(t *testing.T) {
		svc, pr, _, client := setupProjectionAlertLifecycle(t, db.StateClosed, true)
		var repo db.Repository
		if err := svc.DB.First(&repo, pr.RepositoryID).Error; err != nil {
			t.Fatal(err)
		}
		lbl := db.Label{RepositoryID: repo.ID, Name: MergeIntegritySupersededLabel, Color: "6e7781"}
		if err := svc.DB.Create(&lbl).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.DB.Model(&pr).Updates(map[string]any{
			"body": db.LargeText("[AGS-INTEGRITY-SUPERSEDED] Merge-Integrity-Superseded-By: main"),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.DB.Model(&pr).Association("Labels").Append(&lbl); err != nil {
			t.Fatal(err)
		}
		row := client.rows[0]
		row.MergeCommitSHA = strings.Repeat("e", 40)
		row.Labels = []string{MergeIntegritySupersededLabel}
		row.Body = "[AGS-INTEGRITY-SUPERSEDED] Merge-Integrity-Superseded-By: main"
		client.rows[0], client.exactRows[42] = row, row

		ctx := context.Background()
		if err := svc.recordPullRequestIntegrityFailure(ctx, "example-owner/demo", pullRequestProjectionIntegrityRef(pr.Number), pr,
			forgejointegration.ProjectionFailureSHADrift, pr.MergeCommitSHA, row.MergeCommitSHA, "merge sha mismatch", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		recorded, err := svc.scanForgejoPullRequestIntegrity(ctx, "example-owner/demo")
		if err != nil || recorded != 0 {
			t.Fatalf("expected audited supersession to suppress historical merge SHA mismatch, got recorded=%d err=%v", recorded, err)
		}
		var state db.ProjectionRefState
		if err := svc.DB.Where("ref = ?", pullRequestProjectionIntegrityRef(pr.Number)).First(&state).Error; err != nil {
			t.Fatal(err)
		}
		if state.Status != ProjectionStatusResolved {
			t.Fatalf("expected resolved state after supersession, got %s", state.Status)
		}
	})

	t.Run("superseded-closed-pr-resolves-even-when-forgejo-pr-missing", func(t *testing.T) {
		svc, pr, _, client := setupProjectionAlertLifecycle(t, db.StateClosed, false)
		var repo db.Repository
		if err := svc.DB.First(&repo, pr.RepositoryID).Error; err != nil {
			t.Fatal(err)
		}
		lbl := db.Label{RepositoryID: repo.ID, Name: MergeIntegritySupersededLabel, Color: "6e7781"}
		if err := svc.DB.Create(&lbl).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.DB.Model(&pr).Updates(map[string]any{
			"body": db.LargeText("[AGS-INTEGRITY-SUPERSEDED] Merge-Integrity-Superseded-By: main"),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := svc.DB.Model(&pr).Association("Labels").Append(&lbl); err != nil {
			t.Fatal(err)
		}
		client.rows = nil
		delete(client.exactRows, 42)

		ctx := context.Background()
		if err := svc.recordPullRequestIntegrityFailure(ctx, "example-owner/demo", pullRequestProjectionIntegrityRef(pr.Number), pr,
			forgejointegration.ProjectionFailurePullRequestProjectionMissing, pr.HeadSHA, "", "missing", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		recorded, err := svc.scanForgejoPullRequestIntegrity(ctx, "example-owner/demo")
		if err != nil || recorded != 0 {
			t.Fatalf("expected superseded closed PR with missing Forgejo PR to resolve, got recorded=%d err=%v", recorded, err)
		}
		var state db.ProjectionRefState
		if err := svc.DB.Where("ref = ?", pullRequestProjectionIntegrityRef(pr.Number)).First(&state).Error; err != nil {
			t.Fatal(err)
		}
		if state.Status != ProjectionStatusResolved {
			t.Fatalf("expected resolved state, got %s", state.Status)
		}
	})

	t.Run("closed-unmerged-ags-pr-does-not-close-open-forgejo-pr-with-mismatched-head-or-reopen-intent", func(t *testing.T) {
		svc, pr, projection, client := setupProjectionAlertLifecycle(t, db.StateClosed, false)
		openRow := client.rows[0]
		openRow.State = db.StateOpen
		openRow.Merged = false
		openRow.HeadSHA = strings.Repeat("f", 40)
		client.rows[0], client.exactRows[42] = openRow, openRow
		if err := svc.DB.Model(&projection).Update("state", ProjectionStateOpen).Error; err != nil {
			t.Fatal(err)
		}
		recorded, err := svc.scanForgejoPullRequestIntegrity(context.Background(), "example-owner/demo")
		if err != nil || recorded != 1 {
			t.Fatalf("expected mismatched head open Forgejo PR to record drift without closing, got recorded=%d err=%v", recorded, err)
		}
		if client.exactRows[42].State != db.StateOpen {
			t.Fatalf("mismatched open Forgejo PR was closed during scan: %#v", client.exactRows[42])
		}

		// Matching head, but concurrent reopen intent recorded in DB before close helper executes:
		openRow.HeadSHA = pr.HeadSHA
		client.rows[0], client.exactRows[42] = openRow, openRow
		staleObserved := pr
		if err := svc.DB.Model(&db.PullRequest{}).Where("id = ?", pr.ID).Updates(map[string]any{
			"forgejo_reopen_pending": true,
			"lifecycle_generation":   pr.LifecycleGeneration + 1,
		}).Error; err != nil {
			t.Fatal(err)
		}
		closed, err := svc.closeStaleOpenForgejoProjectionFromScan(context.Background(), "example-owner/demo", staleObserved, projection, time.Now().UTC())
		if err != nil || closed {
			t.Fatalf("expected concurrent reopen intent to block scan close, got closed=%v err=%v", closed, err)
		}
		if client.exactRows[42].State != db.StateOpen {
			t.Fatalf("reopening Forgejo PR was closed by stale scan snapshot")
		}
	})
}

func TestScanMirrorProjectionDriftFairCursorAndUnreadyCredentials(t *testing.T) {
	svc := setupProjectionLifecycleSQLiteService(t)
	ctx := context.Background()
	store, err := gitstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc.Git = store

	var owner db.User
	if err := svc.DB.First(&owner, "login = ?", "example-owner").Error; err != nil {
		t.Fatal(err)
	}
	repo2 := db.Repository{OwnerID: owner.ID, Name: "demo-two", FullName: "example-owner/demo-two", DefaultBranch: "main"}
	if err := svc.DB.Create(&repo2).Error; err != nil {
		t.Fatal(err)
	}
	for _, full := range []string{"example-owner/demo", "example-owner/demo-two"} {
		if err := store.Init(ctx, full, "main", true); err != nil {
			t.Fatal(err)
		}
	}
	agsPath1, _ := store.GetRepoPath(ctx, "example-owner/demo")
	mainSHA1, _ := store.HeadSHA(ctx, "example-owner/demo", "main")
	tree1 := strings.TrimSpace(runProjectionGit(t, agsPath1, "rev-parse", mainSHA1+"^{tree}"))
	divergedSHA := strings.TrimSpace(runProjectionGit(t, agsPath1, "commit-tree", tree1, "-m", "diverged"))

	agsPath2, _ := store.GetRepoPath(ctx, "example-owner/demo-two")
	mainSHA2, _ := store.HeadSHA(ctx, "example-owner/demo-two", "main")

	remoteParent := t.TempDir()
	remote1 := filepath.Join(remoteParent, "example-owner", "demo.git")
	remote2 := filepath.Join(remoteParent, "example-owner", "demo-two.git")
	runProjectionGit(t, remoteParent, "init", "--bare", remote1)
	runProjectionGit(t, remoteParent, "init", "--bare", remote2)
	runProjectionGit(t, agsPath1, "push", remote1, divergedSHA+":refs/heads/main")
	runProjectionGit(t, agsPath2, "push", remote2, mainSHA2+":refs/heads/main")

	if err := svc.RecordGitLabProjectionFailure(ctx, "example-owner/demo", ForgejoRefChange{Ref: "refs/heads/main", After: mainSHA1}, fmt.Errorf("diverged")); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordGitLabProjectionFailure(ctx, "example-owner/demo-two", ForgejoRefChange{Ref: "refs/heads/main", After: mainSHA2}, fmt.Errorf("transient")); err != nil {
		t.Fatal(err)
	}

	// 1. Unready credentials (empty Token) must NOT falsely resolve active drift as excluded.
	svc.GitLabIntegration = gitlabintegration.New(gitlabintegration.Config{
		Enabled:        true,
		BaseURL:        "file://" + remoteParent,
		Token:          "",
		MergeAuthority: "forgejo",
	}, nil)
	resolvedUnready, unreadyErr := svc.ScanMirrorProjectionDrift(ctx, 10)
	if unreadyErr == nil || resolvedUnready != 0 {
		t.Fatalf("expected readiness error and 0 false resolutions when token missing, got resolved=%d err=%v", resolvedUnready, unreadyErr)
	}

	// 2. Fair cursor with limit=1 advances past unresolved repo-1 to resolve converged repo-2 on tick 2.
	svc.mirrorProjectionScanCursor = 0
	svc.GitLabIntegration = gitlabintegration.New(gitlabintegration.Config{
		Enabled:        true,
		BaseURL:        "file://" + remoteParent,
		Token:          "valid-token",
		MergeAuthority: "forgejo",
	}, nil)
	r1, err := svc.ScanMirrorProjectionDrift(ctx, 1)
	if err != nil || r1 != 0 || svc.mirrorProjectionScanCursor == 0 {
		t.Fatalf("tick 1 expected 0 resolved and non-zero cursor, got r1=%d cursor=%d err=%v", r1, svc.mirrorProjectionScanCursor, err)
	}
	r2, err := svc.ScanMirrorProjectionDrift(ctx, 1)
	if err != nil || r2 != 1 {
		t.Fatalf("tick 2 expected 1 resolved for demo-two, got r2=%d err=%v", r2, err)
	}
	if svc.mirrorProjectionScanCursor != 0 {
		t.Fatalf("expected cursor to wrap to 0 after reaching end, got %d", svc.mirrorProjectionScanCursor)
	}
}

func TestClosedGitHubShadowPRDoesNotFalselyResolveBranchDrift(t *testing.T) {
	svc, pr, client, pushes := retryGitHubService(t)
	ctx := context.Background()
	store, err := gitstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Init(ctx, "example-owner/demo", "main", true); err != nil {
		t.Fatal(err)
	}
	svc.Git = store
	repoPath, _ := store.GetRepoPath(ctx, "example-owner/demo")

	if err := svc.RecordGitHubProjectionFailure(ctx, "example-owner/demo", ForgejoRefChange{Ref: "refs/heads/" + pr.HeadRef, After: pr.HeadSHA}, fmt.Errorf("push failed")); err != nil {
		t.Fatal(err)
	}
	client.exists = true
	client.remote = githubintegration.PullRequest{Number: 8, State: "closed", HTMLURL: "https://github.example/fixture/repo/pull/8"}

	res, handled, err := svc.ensureGitHubShadowPullRequestOnce(ctx, "example-owner/demo", repoPath, pr.HeadSHA, pr)
	if err != nil || !handled || res.State != "closed" || *pushes != 0 {
		t.Fatalf("unexpected shadow result: res=%#v handled=%v pushes=%d err=%v", res, handled, *pushes, err)
	}
	var state db.ProjectionRefState
	if err := svc.DB.Where("provider = ? AND ref = ?", ProjectionProviderGitHub, "refs/heads/"+pr.HeadRef).First(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.Status != ProjectionStatusActive {
		t.Fatalf("closed shadow PR without branch push falsely resolved ref drift: %#v", state)
	}

	// Verify sqlLikeEscapeClause dialect helper directly as well.
	if got := sqlLikeEscapeClause(&gorm.DB{Config: &gorm.Config{}}); got != ` ESCAPE '\'` {
		t.Fatalf("unexpected default escape clause: %q", got)
	}
}
