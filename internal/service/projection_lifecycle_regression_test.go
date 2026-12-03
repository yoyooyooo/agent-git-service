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
	"github.com/ngaut/agent-git-service/internal/gitlabintegration"
	"github.com/ngaut/agent-git-service/internal/gitstore"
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
}
