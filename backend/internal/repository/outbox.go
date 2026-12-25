package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"disk/internal/model"

	"gorm.io/gorm"
)

const (
	OutboxMaxRetryCount = 8
	OutboxClaimLease    = 60 * time.Second
)

type StorageCleanupPayload struct {
	StorageKey string `json:"storage_key"`
	Reason     string `json:"reason"`
}

type OutboxRepository struct {
	db *gorm.DB
}

func NewOutboxRepository(db *gorm.DB) *OutboxRepository {
	return &OutboxRepository{db: db}
}

// WriteStorageCleanupEventTx 在业务事务内原子写入待清理的物理对象事件。
func WriteStorageCleanupEventTx(tx *gorm.DB, storageKey, reason string, now time.Time) error {
	if tx == nil || storageKey == "" {
		return nil
	}
	payloadBytes, err := json.Marshal(StorageCleanupPayload{
		StorageKey: storageKey,
		Reason:     reason,
	})
	if err != nil {
		return fmt.Errorf("marshal outbox payload: %w", err)
	}
	event := model.OutboxEvent{
		EventID:     newOutboxEventID(),
		EventType:   model.OutboxEventTypeStorageCleanup,
		Payload:     string(payloadBytes),
		Status:      model.OutboxStatusPending,
		RetryCount:  0,
		NextRetryAt: now.UTC(),
		CreatedAt:   now.UTC(),
		UpdatedAt:   now.UTC(),
	}
	return tx.Create(&event).Error
}

// WriteStorageCleanupEvent 在非事务补偿路径（如同步删对象失败）单独写入 Outbox 事件兜底。
func (r *OutboxRepository) WriteStorageCleanupEvent(ctx context.Context, storageKey, reason string) error {
	if r == nil || r.db == nil || storageKey == "" {
		return nil
	}
	return WriteStorageCleanupEventTx(r.db.WithContext(ctx), storageKey, reason, time.Now())
}

// ClaimPendingEvents 扫描到期 PENDING 事件，并以 60s 租约乐观锁抢占（防多实例重复投递）。
func (r *OutboxRepository) ClaimPendingEvents(ctx context.Context, now time.Time, limit int) ([]model.OutboxEvent, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	nowUTC := now.UTC()
	var candidates []model.OutboxEvent
	if err := r.db.WithContext(ctx).
		Where("status = ? AND next_retry_at <= ? AND event_type = ?", model.OutboxStatusPending, nowUTC, model.OutboxEventTypeStorageCleanup).
		Order("id ASC").
		Limit(limit).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	leaseUntil := nowUTC.Add(OutboxClaimLease)
	claimed := make([]model.OutboxEvent, 0, len(candidates))
	for _, ev := range candidates {
		res := r.db.WithContext(ctx).
			Model(&model.OutboxEvent{}).
			Where("id = ? AND status = ? AND next_retry_at <= ? AND event_type = ?", ev.ID, model.OutboxStatusPending, nowUTC, model.OutboxEventTypeStorageCleanup).
			Updates(map[string]any{
				"next_retry_at": leaseUntil,
				"updated_at":    nowUTC,
			})
		if res.Error == nil && res.RowsAffected == 1 {
			claimed = append(claimed, ev)
		}
	}
	return claimed, nil
}

func (r *OutboxRepository) MarkSent(ctx context.Context, id uint64, now time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.WithContext(ctx).
		Model(&model.OutboxEvent{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"status":     model.OutboxStatusSent,
			"last_error": nil,
			"updated_at": now.UTC(),
		}).Error
}

func (r *OutboxRepository) MarkRetryOrFailed(ctx context.Context, ev model.OutboxEvent, errMsg string, now time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	nextRetryCount := ev.RetryCount + 1
	status := model.OutboxStatusPending
	// 指数退避：5s, 10s, 20s, 40s, 80s... 上限 10 分钟
	delay := time.Duration(5<<min(nextRetryCount-1, 7)) * time.Second
	if delay > 10*time.Minute {
		delay = 10 * time.Minute
	}
	if nextRetryCount >= OutboxMaxRetryCount {
		status = model.OutboxStatusFailed
	}
	return r.db.WithContext(ctx).
		Model(&model.OutboxEvent{}).
		Where("id = ?", ev.ID).
		Updates(map[string]any{
			"status":        status,
			"retry_count":   nextRetryCount,
			"next_retry_at": now.UTC().Add(delay),
			"last_error":    errMsg,
			"updated_at":    now.UTC(),
		}).Error
}

func newOutboxEventID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("evt-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}
