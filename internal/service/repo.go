// Package service holds the business logic for all GitHub entities.
// Handlers call service functions; service functions talk to DB and gitstore.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/delegationpolicy"
	"github.com/ngaut/agent-git-service/internal/embedding"
	"github.com/ngaut/agent-git-service/internal/executioncontext"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/githubintegration"
	"github.com/ngaut/agent-git-service/internal/gitlabintegration"
	"github.com/ngaut/agent-git-service/internal/gitstore"
	"github.com/ngaut/agent-git-service/internal/integrations"
	"github.com/ngaut/agent-git-service/internal/multicaprojection"
	"github.com/ngaut/agent-git-service/internal/sessionauthority"
	"github.com/ngaut/agent-git-service/internal/wikicatalog"
)

// Repository lookup convention:
// Public-facing methods accept repoFullName (e.g. "owner/repo") since that
// is what API callers provide. Internal helpers use numeric repo IDs for
// efficiency. This dual approach is by design.

// Service groups the shared dependencies injected into every service method.
// All methods access the database through s.DBForCtx(ctx) which returns the
// per-request DB when available, falling back to s.DB.
type Service struct {
	Ctx         context.Context
	DB          *gorm.DB
	Git         *gitstore.Store
	WikiCatalog *wikicatalog.Catalog
	WikiBlob    *wikicatalog.BlobStore
	BaseURL     string
	// PublicAPIBaseURL overrides generated API links without changing canonical
	// Git URLs, callback destinations or browser URLs.
	PublicAPIBaseURL string
	// SourceRevision is the exact build-time AGS source SHA. Durable authority
	// receipts fail closed when it is absent or not a full Git object ID.
	SourceRevision     string
	Embedder           embedding.Embedder
	AllowAnyToken      bool
	OIDC               OIDCProvider
	ConnectedLogin     ConnectedLoginProvider
	ForgejoIntegration *forgejointegration.Integration
	// CI is selected independently of Git hosting/projection. Nil means native Actions.
	CI *cibackend.Registry
	// RepositoryConfiguration is the opt-in, file-owned administrator control.
	RepositoryConfiguration *integrations.RepositoryStore
	// ProtectedTokenValues are bootstrap credentials (ADMIN_TOKEN and the seed
	// token) that the user token API must never delete: losing one locks every
	// host that shares it out until the process restarts and reseeds it.
	ProtectedTokenValues []string
	// DisableForgejoProjectionWorker leaves admitted durable Forgejo PR projection
	// jobs queued without starting the in-process worker. Delegated admission
	// denials are persisted failed_terminal before this flag is considered.
	// Operators/tests can resume admitted jobs later with ResumePendingForgejoProjectionJobs.
	DisableForgejoProjectionWorker     bool
	ForgejoProjectionWorkerTimeout     time.Duration
	ForgejoProjectionWorkerMaxAttempts int
	ForgejoSuccessCommentClaimTTL      time.Duration
	ForgejoProjectionWorkerRetryDelay  time.Duration
	GitLabIntegration                  *gitlabintegration.Integration
	GitHubIntegration                  *githubintegration.Integration
	DisableGitHubProjectionWorker      bool
	githubProjectionJobLocks           sync.Map
	githubProjectionScanMu             sync.Mutex
	githubProjectionScanCursor         uint
	mirrorProjectionScanMu             sync.Mutex
	mirrorProjectionScanCursor         uint
	MulticaProjection                  *multicaprojection.Projection
	ExecutionContextPuller             interface {
		Pull(context.Context, executioncontext.PullRequest) (executioncontext.PullResult, error)
	}
	DelegationPolicies            *delegationpolicy.Set
	PrincipalSessions             *sessionauthority.Set
	MulticaIncidentNotifier       MulticaIncidentNotifier
	MulticaIncidentNotifyThrottle time.Duration
	PullRequestMergeNotifier      PullRequestMergeNotifier
	OutboundDispatcher            OutboundDispatcher
	OutboundEventTargets          map[string][]OutboundTarget
	OutboundEventRepos            map[string][]string
	// AccessGrantRequireCI reports whether workload pr.merge must see exact-head CI
	// success for the given repository full name. Nil means require CI everywhere.
	AccessGrantRequireCI func(repoFullName string) bool

	outboundWorkerHealthMu sync.RWMutex
	outboundWorkerHealth   OutboundWorkerHealth

	WorkflowExecEnabled bool
	WorkflowExecImage   string
	WorkflowExecTimeout time.Duration
	WorkflowExecCPUs    string
	WorkflowExecMemory  string
	WorkflowExecPids    int
	WorkflowExecNoFile  int
	WorkflowExecTmpfs   string

	// Wg tracks background goroutines (embeddings, workflow execution,
	// post-push sync) so main can wait for them to finish during shutdown.
	Wg sync.WaitGroup

	// embedSemOnce and embedSem limit concurrent external embedding API
	// calls to prevent rate-limit errors or socket exhaustion during bulk
	// operations. The semaphore is lazily initialized on first use.
	embedSemOnce sync.Once
	embedSem     chan struct{}

	// vectorInitMu and vectorInitDBs track per-connection-pool vector column
	// initialization so short-lived GORM sessions do not repeat schema probes.
	vectorInitMu  sync.Mutex
	vectorInitDBs map[*sql.DB]bool

	// wikiSearchEmbeddingColumns caches whether each database has the optional
	// wiki embedding column. Both present and absent results are cached.
	wikiSearchEmbeddingColumnMu sync.Mutex
	wikiSearchEmbeddingColumns  map[*sql.DB]bool

	// workflowSyncMu serializes workflow syncs per repository so stale snapshot
	// cleanup cannot race with a newer push's sync.
	workflowSyncMuOnce sync.Once
	workflowSyncMu     map[string]*sync.Mutex
	workflowSyncMapMu  sync.Mutex

	wikiGitIngestSyncMuOnce sync.Once
	wikiGitIngestSyncMu     map[string]*sync.Mutex
	wikiGitIngestSyncMapMu  sync.Mutex

	wikiSearchProjectionMu         sync.Mutex
	wikiSearchProjectionDrains     map[string]bool
	wikiSearchProjectionWake       map[string]uint64
	wikiSearchProjectionWorkerOnce sync.Once

	wikiReferenceQueuesMu           sync.Mutex
	wikiReferenceQueues             map[string]*wikiReferenceQueue
	wikiReferenceRecoveryWorkerOnce sync.Once

	wikiBgGitIngestMuOnce sync.Once
	wikiBgGitIngestMu     map[string]struct{}
	wikiBgGitIngestMapMu  sync.RWMutex

	wikiBgCompactionMuOnce sync.Once
	wikiBgCompactionMu     map[string]string
	wikiBgCompactionMapMu  sync.RWMutex

	workflowStepRunner workflowStepRunner

	// tokenTouchCache deduplicates TouchToken DB writes in-memory.
	tokenTouchCache sync.Map

	wikiBacklinksMu    sync.RWMutex
	wikiBacklinksCache map[string]map[string]wikiBacklinkCacheEntry

	webhookWorkersOnce sync.Once
	webhookJobs        chan webhookJob

	// forgejoWorkflowActionLocks serializes action-label handling per projected Forgejo PR.
	forgejoWorkflowActionLocks sync.Map

	// forgejoProjectionJobLocks deduplicates in-process workers for the same durable job.
	forgejoProjectionJobLocks sync.Map

	// forgejoProjectionLocks serializes Forgejo push/PR ensure per AGS repo/ref/PR.
	forgejoProjectionLocks sync.Map

	// testWikiGitIngestAfterSnapshot is a test-only hook used to
	// coordinate concurrent ingest callers after they have loaded the
	// catalog/git snapshot but before they replay any git commits.
	testWikiGitIngestAfterSnapshot func(repoFullName string)

	// testWikiBackgroundGitIngestStarted is a test-only hook fired when a
	// repo-scoped background wiki git ingest is claimed and scheduled.
	testWikiBackgroundGitIngestStarted func(repoFullName string)

	// testWikiCompactRefUpdateFailure lets tests force the compact ref update
	// path to fail after the catalog transaction commits.
	testWikiCompactRefUpdateFailure func(repoFullName, commitSHA string) error

	// testWikiPostCommitEffects is a test-only hook used to pause ordered
	// reference/search side effects after the catalog and Git ref are committed.
	testWikiPostCommitEffects func(repoFullName string, result wikicatalog.ChangeSetResult)

	// testWikiPreparedPublishFailure lets tests force prepared REST commit
	// publication to fail after the catalog transaction commits.
	testWikiPreparedPublishFailure func(repoFullName, commitSHA string) error

	// testWikiPreparedPersist lets tests pause or fail Git object persistence
	// while the catalog transaction proceeds independently.
	testWikiPreparedPersist func(repoFullName, commitSHA string) error

	// testWikiRESTSnapshot is a test-only hook fired after a REST writer captures
	// its catalog snapshot and before it waits for the repository Git lock.
	testWikiRESTSnapshot func(repoFullName string)

	// testWikiReceivePackIngestFailure lets handler tests force the post-ref
	// receive-pack catalog ingest to fail.
	testWikiReceivePackIngestFailure func(repoFullName string) error

	// testWikiGitRepairObligationLoaded is a test-only hook used to stage
	// cross-instance stale repair-obligation consumers after they load a row.
	testWikiGitRepairObligationLoaded func(repoFullName string, obligation db.WikiGitRepairObligation)

	// testWikiCompactionJobStarted is a test-only hook fired after the async
	// compaction worker marks a job running.
	testWikiCompactionJobStarted func(jobID string)

	// testWikiCompactionJobContinue is a test-only hook that can block the
	// async compaction worker until tests allow it to proceed.
	testWikiCompactionJobContinue func(jobID string)

	// testCreatePRRetry is a test-only hook fired after a retryable PR
	// transaction failure and before the next authority evaluation.
	testCreatePRRetry func(attempt int)
	// testCreatePRRefBeforeWrite fires after the PR DB fact commits and before
	// the final delegated check guarding the repository ref mutation.
	testCreatePRRefBeforeWrite func()

	// testAuthorityBoundaryTransaction can wrap an entire receipt transaction
	// to simulate ambiguous commit-time conflicts in hermetic tests.
	testAuthorityBoundaryTransaction func(attempt int, run func(*gorm.DB) error) error

	// testDelegatedProviderWrite can inject a final provider-seam denial after
	// higher-level admission has completed.
	testDelegatedProviderWrite func() error

	// testForgejoSuccessCommentBeforeWrite simulates process failure after the
	// durable lease is claimed but before the provider write. The after-write
	// hook simulates failure after provider acceptance but before AGS readback.
	testForgejoSuccessCommentBeforeWrite  func() error
	testForgejoSuccessCommentAfterWrite   func() error
	testForgejoTerminalDenialBeforeCommit func()
	// testForgejoActionDispatchAfterCAS advances an intent after a successful
	// dispatch acknowledgement CAS but before its required fresh readback.
	testForgejoActionDispatchAfterCAS func(intentID string)
	// testGenericProjectionBeforeFinalCAS injects a transaction-local change
	// after mapping upsert so tests can prove a failed generation CAS rolls the
	// mapping back with the job transition.
	testGenericProjectionBeforeFinalCAS func(*gorm.DB)
}

type scopedRepoKey struct {
	db     *sql.DB
	repoID uint
	repo   string
}

func (s *Service) getForgejoWorkflowActionMu(externalRepo string, prNumber int) *sync.Mutex {
	key := fmt.Sprintf("%s#%d", strings.TrimSpace(externalRepo), prNumber)
	v, _ := s.forgejoWorkflowActionLocks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (s *Service) workflowSyncMuInit() {
	s.workflowSyncMu = make(map[string]*sync.Mutex)
}

func (s *Service) getWorkflowSyncMu(repoFullName string) *sync.Mutex {
	s.workflowSyncMuOnce.Do(s.workflowSyncMuInit)

	s.workflowSyncMapMu.Lock()
	defer s.workflowSyncMapMu.Unlock()

	mu, ok := s.workflowSyncMu[repoFullName]
	if !ok {
		mu = &sync.Mutex{}
		s.workflowSyncMu[repoFullName] = mu
	}
	return mu
}

func (s *Service) wikiGitIngestSyncMuInit() {
	s.wikiGitIngestSyncMu = make(map[string]*sync.Mutex)
}

func (s *Service) getWikiGitIngestSyncMu(key scopedRepoKey) *sync.Mutex {
	s.wikiGitIngestSyncMuOnce.Do(s.wikiGitIngestSyncMuInit)

	s.wikiGitIngestSyncMapMu.Lock()
	defer s.wikiGitIngestSyncMapMu.Unlock()

	muKey := s.scopedRepoMutexKey(key)
	mu, ok := s.wikiGitIngestSyncMu[muKey]
	if !ok {
		mu = &sync.Mutex{}
		s.wikiGitIngestSyncMu[muKey] = mu
	}
	return mu
}

func (s *Service) wikiBgGitIngestMuInit() {
	s.wikiBgGitIngestMu = make(map[string]struct{})
}

func (s *Service) wikiBgCompactionMuInit() {
	s.wikiBgCompactionMu = make(map[string]string)
}

func (s *Service) claimWikiBackgroundGitIngest(key scopedRepoKey) bool {
	s.wikiBgGitIngestMuOnce.Do(s.wikiBgGitIngestMuInit)

	s.wikiBgGitIngestMapMu.Lock()
	defer s.wikiBgGitIngestMapMu.Unlock()

	muKey := s.scopedRepoMutexKey(key)
	if _, ok := s.wikiBgGitIngestMu[muKey]; ok {
		return false
	}
	s.wikiBgGitIngestMu[muKey] = struct{}{}
	return true
}

func (s *Service) releaseWikiBackgroundGitIngest(key scopedRepoKey) {
	s.wikiBgGitIngestMuOnce.Do(s.wikiBgGitIngestMuInit)

	s.wikiBgGitIngestMapMu.Lock()
	defer s.wikiBgGitIngestMapMu.Unlock()
	delete(s.wikiBgGitIngestMu, s.scopedRepoMutexKey(key))
}

func (s *Service) claimWikiBackgroundCompaction(key scopedRepoKey, jobID string) bool {
	s.wikiBgCompactionMuOnce.Do(s.wikiBgCompactionMuInit)

	s.wikiBgCompactionMapMu.Lock()
	defer s.wikiBgCompactionMapMu.Unlock()

	muKey := s.scopedRepoMutexKey(key)
	if _, ok := s.wikiBgCompactionMu[muKey]; ok {
		return false
	}
	s.wikiBgCompactionMu[muKey] = jobID
	return true
}

func (s *Service) releaseWikiBackgroundCompaction(key scopedRepoKey, jobID string) {
	s.wikiBgCompactionMuOnce.Do(s.wikiBgCompactionMuInit)

	s.wikiBgCompactionMapMu.Lock()
	defer s.wikiBgCompactionMapMu.Unlock()

	muKey := s.scopedRepoMutexKey(key)
	if activeJobID, ok := s.wikiBgCompactionMu[muKey]; ok && activeJobID == jobID {
		delete(s.wikiBgCompactionMu, muKey)
	}
}

func (s *Service) isWikiBackgroundGitIngestRunning(key scopedRepoKey) bool {
	s.wikiBgGitIngestMuOnce.Do(s.wikiBgGitIngestMuInit)

	s.wikiBgGitIngestMapMu.RLock()
	defer s.wikiBgGitIngestMapMu.RUnlock()
	_, ok := s.wikiBgGitIngestMu[s.scopedRepoMutexKey(key)]
	return ok
}

func (s *Service) wikiRepoKey(ctx context.Context, repo db.Repository) scopedRepoKey {
	key := scopedRepoKey{
		repoID: repo.ID,
		repo:   repo.FullName,
	}
	targetDB := s.DB
	if scopedDB, ok := DBFromContext(ctx); ok && scopedDB != nil {
		targetDB = scopedDB
	}
	if targetDB != nil {
		if sqlDB, err := s.sqlDBHandle(targetDB); err == nil {
			key.db = sqlDB
		}
	}
	return key
}

func (s *Service) scopedRepoMutexKey(key scopedRepoKey) string {
	return fmt.Sprintf("%p:%d:%s", key.db, key.repoID, key.repo)
}

func (s *Service) sqlDBHandle(dbh interface{ DB() (*sql.DB, error) }) (*sql.DB, error) {
	return dbh.DB()
}

// DBForCtx returns the scoped DB when one was injected via ContextWithDB, or
// falls back to s.DB.
func (s *Service) DBForCtx(ctx context.Context) *gorm.DB {
	if ctx == nil {
		return s.DB.WithContext(context.Background())
	}
	if db, ok := DBFromContext(ctx); ok {
		return db.WithContext(ctx)
	}
	return s.DB.WithContext(ctx)
}

// ServerCtx returns the server-lifecycle context, falling back to
// context.Background() when Ctx is nil (e.g. in tests).
func (s *Service) ServerCtx() context.Context {
	if s.Ctx != nil {
		return s.Ctx
	}
	return context.Background()
}

// HTMLBaseURL returns the configured base URL for user-facing links.
func (s *Service) HTMLBaseURL() string {
	return s.BaseURL
}

// APIBaseURL is the configured absolute origin for machine-followed API links.
// An HTML URL must not decide jobs/logs/download routing or force HTTP to HTTPS.
func (s *Service) APIBaseURL() string {
	if s.PublicAPIBaseURL != "" {
		return strings.TrimRight(s.PublicAPIBaseURL, "/")
	}
	return strings.TrimRight(s.BaseURL, "/")
}

// CreateRepoInput holds parameters for creating a repository.
type CreateRepoInput struct {
	OwnerLogin     string
	Name           string
	Description    string
	Visibility     string
	Private        bool
	HasIssues      bool
	HasIssuesSet   bool
	HasWiki        bool
	HasWikiSet     bool
	HasProjects    *bool
	HasDownloads   *bool
	HasDiscussions *bool
	Homepage       string
	IsTemplate     bool
	License        string
	DefaultBranch  string
	AutoInit       bool
	// AddReadme is a fork source-compatibility alias. New callers use AutoInit.
	AddReadme           bool
	AllowMergeCommit    *bool
	AllowSquashMerge    *bool
	AllowRebaseMerge    *bool
	AllowAutoMerge      *bool
	AllowUpdateBranch   *bool
	DeleteBranchOnMerge *bool
	RequireOrgAdmin     bool
	SkipOrgBootstrap    bool
}

// CreateRepo creates a repository in DB and initializes its git storage.
func (s *Service) CreateRepo(ctx context.Context, in CreateRepoInput) (db.Repository, error) {
	if s.Git != nil {
		mutationCtx, release, err := s.Git.BeginMutation(ctx)
		if err != nil {
			return db.Repository{}, err
		}
		defer release()
		ctx = mutationCtx
	}
	owner, err := s.GetUser(ctx, in.OwnerLogin)
	if err != nil {
		return db.Repository{}, fmt.Errorf("service: create repo: owner: %w", err)
	}
	if owner.Type == db.TypeOrganization && in.RequireOrgAdmin {
		if err := s.requireOrgAdminForRepoTarget(ctx, owner.ID); err != nil {
			return db.Repository{}, err
		}
	}
	if in.DefaultBranch == "" {
		in.DefaultBranch = "main"
	}
	visibility, private, err := normalizeRepositoryVisibility(in.Visibility, in.Private)
	if err != nil {
		return db.Repository{}, err
	}
	in.Private = private
	hasProjects := true
	if in.HasProjects != nil {
		hasProjects = *in.HasProjects
	}
	hasDownloads := true
	if in.HasDownloads != nil {
		hasDownloads = *in.HasDownloads
	}
	hasDiscussions := false
	if in.HasDiscussions != nil {
		hasDiscussions = *in.HasDiscussions
	}
	hasIssues := true
	if in.HasIssuesSet {
		hasIssues = in.HasIssues
	} else if in.HasIssues {
		hasIssues = true
	}
	hasWiki := true
	if in.HasWikiSet {
		hasWiki = in.HasWiki
	} else if in.HasWiki {
		hasWiki = true
	}

	var rep db.Repository
	const maxNameRetries = 10
	for attempt := 0; attempt < maxNameRetries; attempt++ {
		fullName := owner.Login + "/" + in.Name
		rep = db.Repository{
			Name:                in.Name,
			FullName:            fullName,
			Description:         in.Description,
			Private:             in.Private,
			Visibility:          visibility,
			OwnerID:             owner.ID,
			DefaultBranch:       in.DefaultBranch,
			License:             in.License,
			IsTemplate:          in.IsTemplate,
			HasIssues:           hasIssues,
			HasWiki:             hasWiki,
			HasProjects:         hasProjects,
			HasDownloads:        hasDownloads,
			HasDiscussions:      hasDiscussions,
			Homepage:            in.Homepage,
			AllowMergeCommit:    true,
			AllowSquashMerge:    true,
			AllowRebaseMerge:    true,
			AllowAutoMerge:      false,
			AllowUpdateBranch:   false,
			DeleteBranchOnMerge: false,
		}
		if in.AllowMergeCommit != nil {
			rep.AllowMergeCommit = *in.AllowMergeCommit
		}
		if in.AllowSquashMerge != nil {
			rep.AllowSquashMerge = *in.AllowSquashMerge
		}
		if in.AllowRebaseMerge != nil {
			rep.AllowRebaseMerge = *in.AllowRebaseMerge
		}
		if in.AllowAutoMerge != nil {
			rep.AllowAutoMerge = *in.AllowAutoMerge
		}
		if in.AllowUpdateBranch != nil {
			rep.AllowUpdateBranch = *in.AllowUpdateBranch
		}
		if in.DeleteBranchOnMerge != nil {
			rep.DeleteBranchOnMerge = *in.DeleteBranchOnMerge
		}
		now := time.Now().UTC()
		rep.CreatedAt = now
		rep.UpdatedAt = now
		values := map[string]any{
			"name":                   rep.Name,
			"full_name":              rep.FullName,
			"description":            rep.Description,
			"owner_id":               rep.OwnerID,
			"parent_id":              rep.ParentID,
			"private":                rep.Private,
			"visibility":             rep.Visibility,
			"fork":                   rep.Fork,
			"default_branch":         rep.DefaultBranch,
			"language":               rep.Language,
			"license":                rep.License,
			"archived":               rep.Archived,
			"disabled":               rep.Disabled,
			"is_template":            rep.IsTemplate,
			"is_mirror":              rep.IsMirror,
			"has_wiki":               rep.HasWiki,
			"has_issues":             rep.HasIssues,
			"has_projects":           rep.HasProjects,
			"has_downloads":          rep.HasDownloads,
			"has_discussions":        rep.HasDiscussions,
			"homepage":               rep.Homepage,
			"allow_merge_commit":     rep.AllowMergeCommit,
			"allow_squash_merge":     rep.AllowSquashMerge,
			"allow_rebase_merge":     rep.AllowRebaseMerge,
			"allow_auto_merge":       rep.AllowAutoMerge,
			"allow_update_branch":    rep.AllowUpdateBranch,
			"delete_branch_on_merge": rep.DeleteBranchOnMerge,
			"open_issue_count":       rep.OpenIssueCount,
			"topics":                 rep.Topics,
			"pushed_at":              rep.PushedAt,
			"created_at":             rep.CreatedAt,
			"updated_at":             rep.UpdatedAt,
		}
		if err := s.DBForCtx(ctx).Model(&db.Repository{}).Create(values).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) || isDuplicateErr(err) {
				return db.Repository{}, fmt.Errorf("%w: repository %s already exists", ErrConflict, fullName)
			}
			return db.Repository{}, fmt.Errorf("service: create repo: db: %w", err)
		}
		if err := s.DBForCtx(ctx).First(&rep, "full_name = ?", fullName).Error; err != nil {
			return db.Repository{}, fmt.Errorf("service: create repo: reload: %w", err)
		}
		if err := ensureIssuePRNumberCounterTx(s.DBForCtx(ctx), rep.ID); err != nil {
			return db.Repository{}, fmt.Errorf("service: create repo: issue/pr counter: %w", err)
		}
		if owner.Type == db.TypeOrganization {
			if in.SkipOrgBootstrap {
				if err := s.DBForCtx(ctx).Transaction(func(tx *gorm.DB) error {
					return s.ensureOrgRepoGovernanceTx(ctx, tx, owner.ID, rep.ID)
				}); err != nil {
					return db.Repository{}, fmt.Errorf("service: create repo: org governance sync: %w", err)
				}
			} else if viewer, ok := UserFromContext(ctx); ok && viewer.ID != 0 {
				if viewer.ID != owner.ID {
					collab := db.Collaborator{
						RepositoryID: rep.ID,
						UserID:       viewer.ID,
						Permission:   "admin",
					}
					if err := upsertCollaboratorTx(s.DBForCtx(ctx), &collab); err != nil {
						return db.Repository{}, fmt.Errorf("service: create repo: bootstrap collaborator: %w", err)
					}
					if err := syncOutsideCollaboratorForOrgTx(s.DBForCtx(ctx), owner.ID, viewer.ID); err != nil {
						return db.Repository{}, fmt.Errorf("service: create repo: bootstrap outside collaborator sync: %w", err)
					}
				}

				if err := s.DBForCtx(ctx).Transaction(func(tx *gorm.DB) error {
					principalIDs := []uint{viewer.ID}
					if viewer.UserKind == db.UserKindAgent {
						humanID, ok, err := boundHumanIDForAgentQuery(tx, viewer.ID)
						if err != nil {
							return err
						}
						if ok {
							principalIDs = append(principalIDs, humanID)
						}
					}

					adminsTeam, err := ensureAdminsPrincipalsTx(tx, owner.ID, principalIDs...)
					if err != nil {
						return err
					}
					return ensureAdminsTeamRepoTx(tx, adminsTeam.ID, rep.ID)
				}); err != nil {
					return db.Repository{}, fmt.Errorf("service: create repo: admins team repo: %w", err)
				}
			}
		}
		break
	}
	if rep.ID == 0 {
		return db.Repository{}, fmt.Errorf("%w: failed to allocate repo name after retries", ErrConflict)
	}

	fullName := rep.FullName
	if err := s.Git.Init(ctx, fullName, in.DefaultBranch, in.AutoInit || in.AddReadme); err != nil {
		// Non-fatal, the repo object still gets returned.
		slog.Error("CreateRepo: git init", "repo", fullName, "error", err)
	}
	_ = s.Git.SetupConfig(ctx, fullName, s.BaseURL)

	if err := preloadRepoFull(s.DBForCtx(ctx)).First(&rep, rep.ID).Error; err != nil {
		return rep, wrapErr(err)
	}
	return rep, nil
}

func normalizeRepositoryVisibility(raw string, private bool) (string, bool, error) {
	visibility := strings.ToLower(strings.TrimSpace(raw))
	switch visibility {
	case "":
		if private {
			return "private", true, nil
		}
		return "public", false, nil
	case "public":
		return "public", false, nil
	case "private":
		return "private", true, nil
	case "internal":
		return "internal", true, nil
	default:
		return "", false, fmt.Errorf("%w: visibility must be public, private, or internal", ErrValidation)
	}
}

func (s *Service) requireOrgAdminForRepoTarget(ctx context.Context, orgID uint) error {
	viewer, ok := UserFromContext(ctx)
	if !ok || viewer.ID == 0 {
		return ErrUnauthorized
	}

	allowed, err := s.IsOrgAdmin(ctx, orgID, viewer.ID)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

func (s *Service) ensureOrgRepoGovernanceTx(ctx context.Context, tx *gorm.DB, orgID, repoID uint) error {
	adminsTeam, err := ensureAdminsTeamTx(tx, orgID)
	if err != nil {
		return err
	}
	if err := ensureAdminsTeamRepoTx(tx, adminsTeam.ID, repoID); err != nil {
		return err
	}

	viewer, ok := UserFromContext(ctx)
	if !ok || viewer.ID == 0 {
		return nil
	}

	principalIDs := []uint{viewer.ID}
	if viewer.UserKind == db.UserKindAgent {
		humanID, ok, err := boundHumanIDForAgentQuery(tx, viewer.ID)
		if err != nil {
			return err
		}
		if ok && humanID != 0 && humanID != viewer.ID {
			principalIDs = append(principalIDs, humanID)
		}
	}

	seen := make(map[uint]struct{}, len(principalIDs))
	for _, principalID := range principalIDs {
		if principalID == 0 {
			continue
		}
		if _, exists := seen[principalID]; exists {
			continue
		}
		seen[principalID] = struct{}{}

		var count int64
		if err := tx.Model(&db.OrganizationMember{}).
			Where("organization_id = ? AND user_id = ? AND role = ?", orgID, principalID, db.OrganizationRoleOwner).
			Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			continue
		}
		if err := ensureAdminsTeamMemberTx(tx, adminsTeam.ID, principalID); err != nil {
			return err
		}
	}

	return nil
}

func (s *Service) lookupRepo(ctx context.Context, fullName string, newQuery func() *gorm.DB) (db.Repository, error) {
	var rep db.Repository
	if err := newQuery().First(&rep, "full_name = ?", fullName).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Resolve historical repo URLs (rename/transfer/claim/merge) via repo_redirects.
			var redir db.RepoRedirect
			if rerr := s.DBForCtx(ctx).First(&redir, "old_full_name = ?", fullName).Error; rerr == nil {
				if err := newQuery().First(&rep, "id = ?", redir.RepoID).Error; err != nil {
					return rep, wrapErrf(err, "repository %s", fullName)
				}
			} else if !errors.Is(rerr, gorm.ErrRecordNotFound) {
				return rep, rerr
			} else {
				return rep, wrapErrf(err, "repository %s", fullName)
			}
		} else {
			return rep, wrapErrf(err, "repository %s", fullName)
		}
	}
	return rep, nil
}

// GetRepo fetches a repository by owner/name.  Results are cached
// per-request via ContextWithRepoCache to avoid redundant DB queries
// when multiple service methods need the same repo in one handler.
func (s *Service) GetRepo(ctx context.Context, fullName string) (db.Repository, error) {
	if cached, ok := repoCacheGet(ctx, fullName); ok {
		if err := s.RequireRepoPermission(ctx, cached.ID, RepoPermissionRead); err != nil {
			return db.Repository{}, err
		}
		return cached, nil
	}
	rep, err := s.lookupRepo(ctx, fullName, func() *gorm.DB {
		return preloadRepoFull(s.DBForCtx(ctx))
	})
	if err != nil {
		return rep, err
	}
	if err := s.RequireRepoPermission(ctx, rep.ID, RepoPermissionRead); err != nil {
		return db.Repository{}, err
	}
	repoCacheSetForLookup(ctx, fullName, rep)
	return rep, nil
}

// CachedRepoPermission returns the per-request repo permission computed earlier
// in the request lifecycle, when available.
func (s *Service) CachedRepoPermission(ctx context.Context, repoID uint) (RepoPermission, bool) {
	return repoPermissionCacheGet(ctx, repoID)
}

// LoadRepoAggregates returns the repo counters used in REST responses,
// caching the result for the lifetime of the request.
func (s *Service) LoadRepoAggregates(ctx context.Context, repoID uint) RepoAggregates {
	if cached, ok := repoAggregatesCacheGet(ctx, repoID); ok {
		return cached
	}

	var row struct {
		ForksCount      int `gorm:"column:forks_count"`
		OpenIssuesCount int `gorm:"column:open_issues_count"`
		StargazersCount int `gorm:"column:stargazers_count"`
	}
	const query = `
SELECT
	(SELECT COUNT(*) FROM repositories WHERE parent_id = ?) AS forks_count,
	(SELECT COUNT(*) FROM issues WHERE repository_id = ? AND state = ?) AS open_issues_count,
	(SELECT COUNT(*) FROM stars WHERE repository_id = ?) AS stargazers_count
`
	if err := s.DBForCtx(ctx).Raw(query, repoID, repoID, db.StateOpen, repoID).Scan(&row).Error; err != nil {
		slog.Warn("LoadRepoAggregates", "repo_id", repoID, "error", err)
		row.ForksCount = s.ForkCount(ctx, repoID)
		row.OpenIssuesCount = s.CountIssuesByRepoID(ctx, repoID)
		row.StargazersCount = s.StarCount(ctx, repoID)
	}

	aggregates := RepoAggregates{
		ForksCount:      row.ForksCount,
		OpenIssuesCount: row.OpenIssuesCount,
		StargazersCount: row.StargazersCount,
	}
	repoAggregatesCacheSet(ctx, repoID, aggregates)
	return aggregates
}

// RepoDiskUsageKB returns a repository's disk usage in kilobytes, caching the
// result for the lifetime of the current request.
func (s *Service) RepoDiskUsageKB(ctx context.Context, repo db.Repository) int {
	if cached, ok := repoDiskUsageCacheGet(ctx, repo.ID); ok {
		return cached
	}
	diskUsageKB := s.GitDiskUsageKB(ctx, repo.FullName)
	repoDiskUsageCacheSet(ctx, repo.ID, diskUsageKB)
	return diskUsageKB
}

// GetRepoIdentity fetches the repository identity fields needed for
// repo-scoped mutations and permission checks without loading REST response
// associations such as Owner, Parent, and Labels.
func (s *Service) GetRepoIdentity(ctx context.Context, fullName string) (db.Repository, error) {
	return s.getRepoBase(ctx, fullName)
}

func (s *Service) getRepoBase(ctx context.Context, fullName string) (db.Repository, error) {
	if cached, ok := repoIdentityCacheGet(ctx, fullName); ok {
		return cached, nil
	}
	rep, err := s.lookupRepo(ctx, fullName, func() *gorm.DB {
		return s.DBForCtx(ctx).Select("id", "full_name", "owner_id", "private")
	})
	if err != nil {
		return rep, err
	}
	perm, err := s.repoVisibilityPermission(ctx, rep)
	if err != nil {
		return db.Repository{}, err
	}
	repoPermissionCacheSet(ctx, rep.ID, perm)
	repoIdentityCacheSetForLookup(ctx, fullName, rep)
	return rep, nil
}

func (s *Service) repoVisibilityPermission(ctx context.Context, rep db.Repository) (RepoPermission, error) {
	viewer, ok := UserFromContext(ctx)
	if ok && viewer.ID != 0 {
		// Agent-owned repositories are the common automation path. Their
		// ownership is already authoritative, and unlike human owners they do
		// not need the legacy organization-admin backfill in HasRepoAccess.
		if viewer.UserKind == db.UserKindAgent && viewer.ID == rep.OwnerID {
			return RepoPermissionAdmin, nil
		}
		perm, err := s.HasRepoAccess(ctx, rep.ID, viewer.ID)
		if err != nil {
			return RepoPermissionNone, err
		}
		if !perm.AtLeast(RepoPermissionRead) && rep.Private {
			return RepoPermissionNone, ErrNotFound
		}
		return perm, nil
	}
	if IsAnonRequest(ctx) && rep.Private {
		return RepoPermissionNone, ErrNotFound
	}
	return RepoPermissionNone, nil
}

// LookupRepoIdentity resolves a repository and redirects without loading
// associations or checking permissions. Callers must enforce authorization.
func (s *Service) LookupRepoIdentity(ctx context.Context, fullName string) (db.Repository, error) {
	return s.lookupRepo(ctx, fullName, func() *gorm.DB {
		return s.DBForCtx(ctx).Select("id", "full_name", "owner_id", "default_branch", "private", "has_wiki", "disabled", "git_storage_id")
	})
}

// GetRepoByID fetches a repository by its numeric DB ID (as a string, e.g. "42").
func (s *Service) GetRepoByID(ctx context.Context, idStr string) (db.Repository, error) {
	var rep db.Repository
	err := preloadRepoFull(s.DBForCtx(ctx)).First(&rep, "id = ?", idStr).Error
	if err != nil {
		return rep, wrapErr(err)
	}
	if err := s.requireRepoPermission(ctx, rep.ID, RepoPermissionRead); err != nil {
		return db.Repository{}, err
	}
	return rep, nil
}

// DeleteRepo removes a repository from the DB and git store.
func (s *Service) DeleteRepo(ctx context.Context, fullName string) error {
	if s.Git != nil {
		mutationCtx, release, err := s.Git.BeginMutation(ctx)
		if err != nil {
			return err
		}
		defer release()
		ctx = mutationCtx
	}
	rep, err := s.GetRepo(ctx, fullName)
	if err != nil {
		return err
	}
	if err := s.requireRepoPermission(ctx, rep.ID, RepoPermissionAdmin); err != nil {
		return err
	}
	fullName = rep.FullName
	if err := s.DBForCtx(ctx).Transaction(func(tx *gorm.DB) error {
		return s.deleteRepoCascade(tx, rep.ID, fullName)
	}); err != nil {
		return err
	}
	RepoCacheInvalidate(ctx, rep.ID)
	if s.Git != nil {
		return s.Git.Delete(ctx, fullName)
	}
	return nil
}

// deleteRepoCascade removes all records related to a repository in ordered phases.
func (s *Service) deleteRepoCascade(tx *gorm.DB, repoID uint, fullName string) error {
	del := func(stmt *gorm.DB) error { return stmt.Error }

	if tx.Dialector.Name() == "sqlite" {
		// SQLite ignores FOR UPDATE. Reserve its writer before any cascade
		// reads: upgrading a deferred read transaction can fail immediately
		// with SQLITE_BUSY when a background writer is waiting to commit.
		if err := tx.Exec("UPDATE repositories SET id = id WHERE id = ?", repoID).Error; err != nil {
			return err
		}
	}

	orgID, err := repoOrganizationIDTx(tx, repoID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	var collaboratorUserIDs []uint
	if orgID != 0 {
		collaboratorUserIDs, err = repoCollaboratorUserIDsTx(tx, repoID)
		if err != nil {
			return err
		}
	}

	// Lock the repo row to prevent concurrent inserts/updates of FK-bound child rows
	// during cascade delete (important for TiDB/MySQL FK enforcement).
	if err := del(tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&db.Repository{}, repoID)); err != nil {
		return err
	}

	// CI namespaces and run provenance belong to this repository too; clean
	// them explicitly even when an embedded database has FK enforcement off.
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.CIResource{})); err != nil {
		return err
	}
	// Use one set for base- and head-repository PRs throughout the cascade.
	// Keep these subqueries live until all PR dependents have been removed.
	prIDs := tx.Model(&db.PullRequest{}).Select("id").Where("repository_id = ? OR head_repository_id = ?", repoID, repoID)
	if err := del(tx.Where("repository_id = ? OR pull_request_id IN (?)", repoID, prIDs).Delete(&db.ClientRunLink{})); err != nil {
		return err
	}

	// Phase 1: Detach forks.
	if err := del(tx.Model(&db.Repository{}).Where("parent_id = ?", repoID).
		Updates(map[string]any{"parent_id": nil, "fork": false})); err != nil {
		return err
	}

	// Phase 2: Workflow child records (jobs, artifacts, runs, workflows, action cache).
	if err := del(tx.Where("run_id IN (?)", tx.Model(&db.WorkflowRun{}).Select("id").Where("repository_id = ?", repoID)).Delete(&db.WorkflowRunJob{})); err != nil {
		return err
	}
	if err := del(tx.Where("run_id IN (?)", tx.Model(&db.WorkflowRun{}).Select("id").Where("repository_id = ?", repoID)).Delete(&db.Artifact{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.WorkflowRun{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Workflow{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.ActionCache{})); err != nil {
		return err
	}

	// Phase 3: PR dependents, including rows owned by another base repository
	// whose PR uses this repository as its head. Attempts precede their jobs;
	// review comments precede their reviews.
	jobIDs := tx.Model(&db.PullRequestProjectionJob{}).Select("id").
		Where("repository_id = ? OR pull_request_id IN (?)", repoID, prIDs)
	if err := del(tx.Where("job_id IN (?)", jobIDs).Delete(&db.PullRequestProjectionJobAttempt{})); err != nil {
		return err
	}
	for _, model := range []any{&db.PullRequestProjectionJob{}, &db.PullRequestProjection{}, &db.PullRequestMulticaLink{}, &db.PullRequestActionIntent{}} {
		if err := del(tx.Where("repository_id = ? OR pull_request_id IN (?)", repoID, prIDs).Delete(model)); err != nil {
			return err
		}
	}
	for _, model := range []any{&db.PRReviewComment{}, &db.PullRequestReview{}, &db.ReviewRequest{}} {
		if err := del(tx.Where("pull_request_id IN (?)", prIDs).Delete(model)); err != nil {
			return err
		}
	}
	if err := del(tx.Where("repository_id = ? OR (subject_type = ? AND subject_id IN (?))", repoID, NotificationSubjectPullRequest, prIDs).Delete(&db.Notification{})); err != nil {
		return err
	}
	// References can point into the deleted repository or originate from a
	// cross-repository PR. Remove them before their source comments/PRs.
	prNumbers := tx.Model(&db.PullRequest{}).Select("number").Where("head_repository_id = ?", repoID).
		Where("pull_requests.repository_id = issue_references.source_repository_id")
	if err := del(tx.Where("source_repository_id = ? OR target_repository_id = ? OR (source_type = ? AND source_pr_number IN (?))",
		repoID, repoID, issueReferenceSourcePullRequestBody, prNumbers).Delete(&db.IssueReference{})); err != nil {
		return err
	}

	// Phase 4: Many2many join tables.
	if err := tx.Exec("DELETE FROM pr_labels WHERE pull_request_id IN (SELECT id FROM pull_requests WHERE repository_id = ? OR head_repository_id = ?)", repoID, repoID).Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM issue_labels WHERE issue_id IN (SELECT id FROM issues WHERE repository_id = ?)", repoID).Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM wiki_page_labels WHERE repository_id = ?", repoID).Error; err != nil {
		return err
	}

	// Phase 5: PRs, then their repository-scoped historical sessions.
	if err := del(tx.Where("repository_id = ? OR head_repository_id = ?", repoID, repoID).Delete(&db.PullRequest{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.DelegatedAgentSession{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.LinkedBranch{})); err != nil {
		return err
	}

	// Phase 6: Issue-related records.
	// Incidents reference issues; milestones must outlive both issues and PRs.
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.RepoIncident{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.ExternalEvent{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.IssueComment{})); err != nil {
		return err
	}
	// Issue events reference issues via FK, so remove them before deleting issues.
	if err := del(tx.Where("issue_id IN (?)", tx.Model(&db.Issue{}).Select("id").Where("repository_id = ?", repoID)).Delete(&db.IssueEvent{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Issue{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Milestone{})); err != nil {
		return err
	}

	// Phase 7: Other records (labels, keys, releases, variables, secrets, rulesets, autolinks, stars).
	// Deployment statuses before deployments (FK dependency).
	if err := del(tx.Where("deployment_id IN (?)", tx.Model(&db.Deployment{}).Select("id").Where("repository_id = ?", repoID)).Delete(&db.DeploymentStatus{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Deployment{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.BranchProtection{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Collaborator{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.TeamRepository{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.CommitStatus{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.WikiGitRepairObligation{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.WikiCompactionJob{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.WikiSearchDocument{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.WikiSearchProjectionTask{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.DependabotAlert{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.RepositoryInvitation{})); err != nil {
		return err
	}
	// Redeliveries have a self-FK. Detach it inside the transaction before
	// deleting the delivery set so row-by-row MySQL/TiDB checks also succeed.
	if err := del(tx.Model(&db.HookDelivery{}).Where("repository_id = ?", repoID).Update("parent_delivery_id", nil)); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.HookDelivery{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Webhook{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Label{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.DeployKey{})); err != nil {
		return err
	}
	// Release assets before releases
	if err := del(tx.Where("release_id IN (?)", tx.Model(&db.Release{}).Select("id").Where("repository_id = ?", repoID)).Delete(&db.ReleaseAsset{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Release{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Variable{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Secret{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Ruleset{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_full_name = ?", fullName).Delete(&db.Autolink{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.Star{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.IssuePRNumberCounter{})); err != nil {
		return err
	}
	// Remove historical redirects before deleting the repo row itself.
	if err := tx.Exec("DELETE FROM repo_redirects WHERE repo_id = ?", repoID).Error; err != nil {
		return err
	}

	// Projection facts belong to this repository. Remove them in the same
	// transaction: FK-enabled databases otherwise reject the delete, and older
	// SQLite connections without enforcement would retain orphaned alerts.
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.ProjectionRefState{})); err != nil {
		return err
	}
	if err := del(tx.Where("repository_id = ?", repoID).Delete(&db.ProjectionEvent{})); err != nil {
		return err
	}

	// Remaining repository FKs and catalog children without declared FKs.
	// Large wiki blobs may be shared by other repositories: decrement only
	// this repository's live references and leave reclamation to catalog GC.
	type blobRefCount struct {
		BlobSHA  string
		Refcount int64
	}
	var liveRefs []blobRefCount
	if err := tx.Model(&db.WikiPage{}).Select("head_blob_sha AS blob_sha, COUNT(*) AS refcount").
		Where("repository_id = ? AND deleted_at IS NULL AND body_size > ?", repoID, wikicatalog.MaxBodyInlineBytes).
		Group("head_blob_sha").Scan(&liveRefs).Error; err != nil {
		return err
	}
	for _, ref := range liveRefs {
		if ref.BlobSHA == "" {
			continue
		}
		if err := del(tx.Model(&db.WikiBlobRef{}).Where("blob_sha = ?", ref.BlobSHA).
			UpdateColumn("refcount", gorm.Expr("refcount - ?", ref.Refcount))); err != nil {
			return err
		}
	}
	pageIDs := tx.Model(&db.WikiPage{}).Select("page_id").Where("repository_id = ?", repoID)
	if err := del(tx.Where("page_id IN (?)", pageIDs).Delete(&db.WikiPageRevision{})); err != nil {
		return err
	}
	for _, model := range []any{
		&db.RepoFlowEnvProjection{}, &db.WikiPageLink{}, &db.WikiPage{}, &db.WikiRepoHead{}, &db.WikiChangeset{},
		&db.WikiPageIndex{}, &db.WikiIndexState{}, &db.WikiBacklink{}, &db.WikiPageHistory{},
		&db.Environment{}, &db.PagesConfig{}, &db.PagesBuild{}, &db.ProjectRepoLink{},
	} {
		if err := del(tx.Where("repository_id = ?", repoID).Delete(model)); err != nil {
			return err
		}
	}

	// Phase 8: Delete repo itself.
	if err := tx.Delete(&db.Repository{ID: repoID}).Error; err != nil {
		return err
	}
	if orgID != 0 {
		for _, userID := range collaboratorUserIDs {
			if err := syncOutsideCollaboratorForOrgTx(tx, orgID, userID); err != nil {
				return err
			}
		}
	}
	return nil
}

// UpdateRepoInput for PATCH /repos/{owner}/{repo}.
type UpdateRepoInput struct {
	Name                *string
	Description         *string
	Private             *bool
	HasIssues           *bool
	HasWiki             *bool
	HasProjects         *bool
	HasDownloads        *bool
	HasDiscussions      *bool
	Homepage            OptionalStringUpdate
	DefaultBranch       *string
	Archived            *bool
	AllowMergeCommit    *bool
	AllowSquashMerge    *bool
	AllowRebaseMerge    *bool
	AllowAutoMerge      *bool
	AllowUpdateBranch   *bool
	DeleteBranchOnMerge *bool
}

type OptionalStringUpdate struct {
	Set   bool
	Value *string
}

// UpdateRepo applies a partial update to a repository.
// When the Name field changes, it delegates to RenameRepo to atomically
// update FullName and the git directory, then applies remaining fields.
func (s *Service) UpdateRepo(ctx context.Context, fullName string, in UpdateRepoInput) (db.Repository, error) {
	if s.Git != nil {
		mutationCtx, release, err := s.Git.BeginMutation(ctx)
		if err != nil {
			return db.Repository{}, err
		}
		defer release()
		ctx = mutationCtx
	}
	// Load repo first so we can validate permissions before any rename.
	baseRep, err := s.GetRepo(ctx, fullName)
	if err != nil {
		return db.Repository{}, err
	}
	if err := s.requireRepoPermission(ctx, baseRep.ID, RepoPermissionWrite); err != nil {
		return db.Repository{}, err
	}

	// If name is changing, delegate the rename (updates FullName + git dir).
	currentFullName := baseRep.FullName
	if in.Name != nil {
		renamed, err := s.RenameRepo(ctx, currentFullName, *in.Name)
		if err != nil {
			return db.Repository{}, fmt.Errorf("service: update repo: rename: %w", err)
		}
		currentFullName = renamed.FullName
	}

	var rep db.Repository
	if err := s.DBForCtx(ctx).Preload("Owner").First(&rep, "full_name = ?", currentFullName).Error; err != nil {
		return rep, wrapErrf(err, "repository %s", currentFullName)
	}
	if in.Description != nil {
		rep.Description = *in.Description
	}
	if in.Private != nil {
		rep.Private = *in.Private
		switch {
		case !*in.Private:
			rep.Visibility = "public"
		case strings.EqualFold(rep.Visibility, "internal"):
			rep.Visibility = "internal"
		default:
			rep.Visibility = "private"
		}
	}
	if in.HasIssues != nil {
		rep.HasIssues = *in.HasIssues
	}
	if in.HasWiki != nil {
		rep.HasWiki = *in.HasWiki
	}
	if in.HasProjects != nil {
		rep.HasProjects = *in.HasProjects
	}
	if in.HasDownloads != nil {
		rep.HasDownloads = *in.HasDownloads
	}
	if in.HasDiscussions != nil {
		rep.HasDiscussions = *in.HasDiscussions
	}
	if in.Homepage.Set {
		if in.Homepage.Value == nil {
			rep.Homepage = ""
		} else {
			rep.Homepage = *in.Homepage.Value
		}
	}
	if in.DefaultBranch != nil {
		rep.DefaultBranch = *in.DefaultBranch
	}
	if in.Archived != nil {
		rep.Archived = *in.Archived
	}
	if in.AllowMergeCommit != nil {
		rep.AllowMergeCommit = *in.AllowMergeCommit
	}
	if in.AllowSquashMerge != nil {
		rep.AllowSquashMerge = *in.AllowSquashMerge
	}
	if in.AllowRebaseMerge != nil {
		rep.AllowRebaseMerge = *in.AllowRebaseMerge
	}
	if in.AllowAutoMerge != nil {
		rep.AllowAutoMerge = *in.AllowAutoMerge
	}
	if in.AllowUpdateBranch != nil {
		rep.AllowUpdateBranch = *in.AllowUpdateBranch
	}
	if in.DeleteBranchOnMerge != nil {
		rep.DeleteBranchOnMerge = *in.DeleteBranchOnMerge
	}
	if err := s.DBForCtx(ctx).Save(&rep).Error; err != nil {
		return rep, err
	}
	// Invalidate by ID so both old and new names are cleared.
	RepoCacheInvalidate(ctx, rep.ID)
	if err := preloadRepoFull(s.DBForCtx(ctx)).First(&rep, rep.ID).Error; err != nil {
		return rep, wrapErr(err)
	}
	repoCacheSet(ctx, rep)
	return rep, nil
}

// UpdateRepoTopics updates the topics for a repository.
func (s *Service) UpdateRepoTopics(ctx context.Context, fullName, topics string) error {
	rep, err := s.GetRepo(ctx, fullName)
	if err != nil {
		return err
	}
	if err := s.requireRepoPermission(ctx, rep.ID, RepoPermissionWrite); err != nil {
		return err
	}
	res := s.DBForCtx(ctx).Model(&db.Repository{}).Where("id = ?", rep.ID).Update("topics", topics)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
