package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ngaut/agent-git-service/internal/db"
)

type OutboundDeliveryGCRetention struct {
	Delivered  time.Duration
	DeadLetter time.Duration
	Limit      int
}

func DefaultOutboundDeliveryGCRetention() OutboundDeliveryGCRetention {
	return OutboundDeliveryGCRetention{
		Delivered:  14 * 24 * time.Hour,
		DeadLetter: 30 * 24 * time.Hour,
		Limit:      500,
	}
}

func (s *Service) GCOutboundDeliveries(ctx context.Context, retention OutboundDeliveryGCRetention) (int, error) {
	if s == nil {
		return 0, fmt.Errorf("service is nil")
	}
	if retention.Delivered <= 0 {
		retention.Delivered = 14 * 24 * time.Hour
	}
	if retention.DeadLetter <= 0 {
		retention.DeadLetter = 30 * 24 * time.Hour
	}
	if retention.Limit <= 0 || retention.Limit > 5000 {
		retention.Limit = 500
	}
	now := time.Now().UTC()
	cutoffs := map[string]time.Time{
		OutboundDeliveryStatusDelivered:  now.Add(-retention.Delivered),
		OutboundDeliveryStatusDeadLetter: now.Add(-retention.DeadLetter),
	}
	protectedDriftKeys, err := s.activeProjectionDriftProtectedKeys(ctx)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for status, cutoff := range cutoffs {
		ids, err := s.selectOutboundDeliveryGCIDs(ctx, status, cutoff, retention.Limit, protectedDriftKeys)
		if err != nil {
			return deleted, err
		}
		if len(ids) == 0 {
			continue
		}
		res := s.DBForCtx(ctx).Where("id IN ?", ids).Delete(&db.OutboundDelivery{})
		if res.Error != nil {
			return deleted, res.Error
		}
		deleted += int(res.RowsAffected)
	}
	return deleted, nil
}

type activeProjectionDriftProtection struct {
	factKeys       map[string]struct{}
	legacyPrefixes map[string]struct{}
}

func (p activeProjectionDriftProtection) empty() bool {
	return len(p.factKeys) == 0 && len(p.legacyPrefixes) == 0
}

func (p activeProjectionDriftProtection) retains(row db.OutboundDelivery) bool {
	if row.EventType != OutboundEventProjectionDrift || row.Status != OutboundDeliveryStatusDelivered {
		return false
	}
	key := strings.TrimSpace(row.IdempotencyKey)
	target := strings.TrimSpace(row.TargetName)
	if key == "" || target == "" {
		return false
	}
	suffix := ":" + target
	if !strings.HasSuffix(key, suffix) {
		return false
	}
	withoutTarget := strings.TrimSuffix(key, suffix)
	if _, ok := p.factKeys[withoutTarget]; ok {
		return true
	}
	if _, ok := p.legacyPrefixes[withoutTarget]; ok {
		return true
	}
	return false
}

// activeProjectionDriftProtectedKeys computes the bounded set of active
// projection-drift idempotency prefixes (at most one current fact key and one
// pre-fact legacy prefix per active ProjectionRefState row) so GC never erases
// the idempotency guard of an unresolved drift generation, while immediately
// releasing resolved or superseded generations after the retention window.
func (s *Service) activeProjectionDriftProtectedKeys(ctx context.Context) (activeProjectionDriftProtection, error) {
	var states []db.ProjectionRefState
	if err := s.DBForCtx(ctx).Where("status = ?", ProjectionStatusActive).Find(&states).Error; err != nil {
		return activeProjectionDriftProtection{}, err
	}
	if len(states) == 0 {
		return activeProjectionDriftProtection{}, nil
	}
	notes := projectionDriftNotificationsFromRows(states)
	out := activeProjectionDriftProtection{
		factKeys:       make(map[string]struct{}, len(notes)),
		legacyPrefixes: make(map[string]struct{}, len(notes)),
	}
	for _, note := range notes {
		generation := note.Generation
		if generation == 0 {
			generation = 1
		}
		provider := strings.TrimSpace(note.Provider)
		if provider == "" {
			provider = ProjectionProviderForgejo
		}
		repo := strings.TrimSpace(note.RepoFullName)
		refKey := firstNonEmptyOutboundString(note.Ref, note.Branch, fmt.Sprint(note.StateID))
		fact := projectionDriftNoticeFact(renderProjectionDriftOutboundText(note, false))
		out.factKeys[fmt.Sprintf("%s:%s:active:%s:%s:g%d:%s", OutboundEventProjectionDrift, provider, repo, refKey, generation, fact)] = struct{}{}
		out.legacyPrefixes[fmt.Sprintf("%s:%s:active:%s:%s:g%d", OutboundEventProjectionDrift, provider, repo, refKey, generation)] = struct{}{}
	}
	return out, nil
}

func (s *Service) selectOutboundDeliveryGCIDs(
	ctx context.Context,
	status string,
	cutoff time.Time,
	limit int,
	protected activeProjectionDriftProtection,
) ([]uint, error) {
	if status != OutboundDeliveryStatusDelivered || protected.empty() {
		var ids []uint
		err := s.DBForCtx(ctx).Model(&db.OutboundDelivery{}).
			Where("status = ? AND updated_at < ?", status, cutoff).
			Order("updated_at ASC, id ASC").
			Limit(limit).
			Pluck("id", &ids).Error
		return ids, err
	}
	ids := make([]uint, 0, limit)
	var lastUpdated time.Time
	var lastID uint
	hasCursor := false
	maxScans := 20
	for scans := 0; scans < maxScans && len(ids) < limit; scans++ {
		query := s.DBForCtx(ctx).Model(&db.OutboundDelivery{}).
			Select("id", "event_type", "status", "target_name", "idempotency_key", "updated_at").
			Where("status = ? AND updated_at < ?", status, cutoff)
		if hasCursor {
			query = query.Where("(updated_at > ?) OR (updated_at = ? AND id > ?)", lastUpdated, lastUpdated, lastID)
		}
		var batch []db.OutboundDelivery
		if err := query.Order("updated_at ASC, id ASC").Limit(limit).Find(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			lastUpdated = row.UpdatedAt
			lastID = row.ID
			hasCursor = true
			if protected.retains(row) {
				continue
			}
			ids = append(ids, row.ID)
			if len(ids) >= limit {
				break
			}
		}
		if len(batch) < limit {
			break
		}
	}
	return ids, nil
}
