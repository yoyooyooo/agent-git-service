package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ngaut/agent-git-service/internal/db"
	"gorm.io/gorm"
)

// ProjectionFailureAlertMetadata carries action identity that is safe to persist
// in a projection-drift outbound payload.
type ProjectionFailureAlertMetadata struct {
	AGSPRNumber        int
	AGSPRURL           string
	ForgejoPRNumber    int
	ForgejoPRURL       string
	Actor              string
	ActionPhase        string
	AGSOldSHA          string
	AGSNewSHA          string
	ExpectedForgejoSHA string
	ActualForgejoSHA   string
	CorrelationID      string
	RecoveryHint       string
}

// ProjectionDriftNotification is a human-facing alert candidate for one active projection drift.
type ProjectionDriftNotification struct {
	StateID      uint
	Generation   uint
	Provider     string
	RepoFullName string
	TargetRepo   string
	Ref          string
	Branch       string
	Type         string
	Authority    string
	AGSSHA       string
	ForgejoSHA   string
	ErrorSummary string
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
	ResolvedAt   time.Time
	ProjectionFailureAlertMetadata
}

func (s *Service) ListProjectionDriftNotifications(ctx context.Context, throttle, gracePeriod time.Duration, limit int) ([]ProjectionDriftNotification, error) {
	if s == nil {
		return nil, fmt.Errorf("service is nil")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	now := time.Now().UTC()
	query := s.DBForCtx(ctx).Where("status = ?", ProjectionStatusActive)
	if gracePeriod > 0 {
		query = query.Where("first_seen_at <= ?", now.Add(-gracePeriod))
	}
	if throttle > 0 {
		cutoff := now.Add(-throttle)
		query = query.Where("last_notified_at IS NULL OR last_notified_at < ?", cutoff)
	}
	query = s.applyProjectionDriftRepoScopeSQL(query)
	rows, err := s.collectEligibleProjectionDriftRows(query, "last_seen_at", limit, true)
	if err != nil {
		return nil, err
	}
	return projectionDriftNotificationsFromRows(rows), nil
}

func (s *Service) ListResolvedProjectionDriftNotifications(ctx context.Context, since time.Time, limit int) ([]ProjectionDriftNotification, error) {
	if s == nil {
		return nil, fmt.Errorf("service is nil")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if since.IsZero() {
		since = time.Now().UTC()
	}
	query := s.DBForCtx(ctx).
		Where("status = ?", ProjectionStatusResolved).
		Where("resolved_at IS NOT NULL").
		Where("resolved_at >= ?", since.UTC()).
		Where("last_notified_at IS NOT NULL").
		Where("resolved_at > last_notified_at")
	query = s.applyProjectionDriftRepoScopeSQL(query)
	rows, err := s.collectEligibleProjectionDriftRows(query, "resolved_at", limit, false)
	if err != nil {
		return nil, err
	}
	return projectionDriftNotificationsFromRows(rows), nil
}

func (s *Service) applyProjectionDriftRepoScopeSQL(query *gorm.DB) *gorm.DB {
	if s == nil || len(s.OutboundEventRepos) == 0 {
		return query
	}
	patterns := s.OutboundEventRepos[OutboundEventProjectionDrift]
	if len(patterns) == 0 {
		return query
	}
	clauses := make([]string, 0, len(patterns))
	args := make([]any, 0, len(patterns))
	escapeClause := sqlLikeEscapeClause(query)
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "*" {
			return query
		}
		if strings.HasSuffix(p, "/*") && !strings.ContainsAny(strings.TrimSuffix(p, "/*"), "*?[") {
			owner := strings.TrimSuffix(p, "/*")
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(owner)
			clauses = append(clauses, "LOWER(repo_full_name) LIKE ?"+escapeClause)
			args = append(args, escaped+"/%")
			continue
		}
		if !strings.ContainsAny(p, "*?[") {
			clauses = append(clauses, "LOWER(repo_full_name) = ?")
			args = append(args, p)
			continue
		}
		return query
	}
	if len(clauses) == 0 {
		return query
	}
	return query.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

func (s *Service) collectEligibleProjectionDriftRows(base *gorm.DB, timeColumn string, limit int, requireSubjectEnabled bool) ([]db.ProjectionRefState, error) {
	batchSize := limit * 2
	if batchSize < 50 {
		batchSize = 50
	}
	out := make([]db.ProjectionRefState, 0, limit)
	var lastTime time.Time
	var lastID uint
	hasCursor := false
	order := timeColumn + " asc, id asc"
	for len(out) < limit {
		query := base.Session(&gorm.Session{})
		if hasCursor {
			query = query.Where("("+timeColumn+" > ?) OR ("+timeColumn+" = ? AND id > ?)", lastTime, lastTime, lastID)
		}
		var batch []db.ProjectionRefState
		if err := query.Order(order).Limit(batchSize).Find(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			rowTime := row.LastSeenAt
			if timeColumn == "resolved_at" && row.ResolvedAt != nil {
				rowTime = *row.ResolvedAt
			}
			lastTime = rowTime
			lastID = row.ID
			hasCursor = true
			if !s.OutboundEventRepoAllowed(OutboundEventProjectionDrift, row.RepoFullName) {
				continue
			}
			if requireSubjectEnabled && !s.isProjectionRefSubjectEnabled(row.Provider, row.RepoFullName, row.Ref) {
				continue
			}
			out = append(out, row)
			if len(out) >= limit {
				break
			}
		}
		if len(batch) < batchSize {
			break
		}
	}
	return out, nil
}

// isProjectionRefSubjectEnabled reports whether a persisted drift row belongs
// to an enabled provider/repository mapping and non-excluded mirror branch.
// When no provider integrations are wired (for pure database unit tests), all
// persisted subjects remain visible.
func (s *Service) isProjectionRefSubjectEnabled(provider, repoFullName, ref string) bool {
	if s == nil || (s.ForgejoIntegration == nil && s.GitLabIntegration == nil && s.GitHubIntegration == nil) {
		return true
	}
	repoFullName = strings.TrimSpace(repoFullName)
	ref = strings.TrimSpace(ref)
	branch, isBranchRef := strings.CutPrefix(ref, "refs/heads/")
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", ProjectionProviderForgejo:
		if s.ForgejoIntegration == nil {
			return false
		}
		if _, err := s.ForgejoIntegration.ConfiguredTargetFullName(repoFullName); err != nil {
			return false
		}
		if isBranchRef && branch != "" && !s.ForgejoIntegration.MirrorBranchEnabled(branch) {
			return false
		}
		return true
	case ProjectionProviderGitLab:
		if s.GitLabIntegration == nil {
			return false
		}
		if _, ok := s.GitLabIntegration.ProjectPathForRepo(repoFullName); !ok {
			return false
		}
		if isBranchRef && branch != "" && !s.GitLabIntegration.MirrorBranchEnabled(branch) {
			return false
		}
		return true
	case ProjectionProviderGitHub:
		if s.GitHubIntegration == nil {
			return false
		}
		if _, ok := s.GitHubIntegration.TargetRepoFor(repoFullName); !ok {
			return false
		}
		if isBranchRef && branch != "" && !s.GitHubIntegration.MirrorBranchEnabled(branch) {
			return false
		}
		return true
	default:
		return true
	}
}

func projectionDriftNotificationsFromRows(rows []db.ProjectionRefState) []ProjectionDriftNotification {
	out := make([]ProjectionDriftNotification, 0, len(rows))
	for _, row := range rows {
		note := ProjectionDriftNotification{
			StateID:      row.ID,
			Generation:   row.Generation,
			Provider:     row.Provider,
			RepoFullName: row.RepoFullName,
			TargetRepo:   row.TargetRepo,
			Ref:          row.Ref,
			Branch:       row.Branch,
			Type:         row.Type,
			Authority:    row.Authority,
			AGSSHA:       row.AGSSHA,
			ForgejoSHA:   row.ExternalSHA,
			ErrorSummary: string(row.ErrorSummary),
			FirstSeenAt:  row.FirstSeenAt,
			LastSeenAt:   row.LastSeenAt,
		}
		if row.ResolvedAt != nil {
			note.ResolvedAt = *row.ResolvedAt
		}
		out = append(out, note)
	}
	return out
}

func (s *Service) MarkProjectionDriftNotified(ctx context.Context, stateID uint, notifiedAt time.Time) error {
	if s == nil || stateID == 0 {
		return nil
	}
	if notifiedAt.IsZero() {
		notifiedAt = time.Now().UTC()
	}
	return s.DBForCtx(ctx).Model(&db.ProjectionRefState{}).Where("id = ?", stateID).Update("last_notified_at", notifiedAt).Error
}
