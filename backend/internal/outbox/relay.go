package outbox

import (
	"context"
	"encoding/json"
	"time"

	"disk/internal/model"
	"disk/internal/mq"
	"disk/internal/repository"
)

type OutboxStore interface {
	ClaimPendingEvents(ctx context.Context, now time.Time, limit int) ([]model.OutboxEvent, error)
	MarkSent(ctx context.Context, id uint64, now time.Time) error
	MarkRetryOrFailed(ctx context.Context, ev model.OutboxEvent, errMsg string, now time.Time) error
}

type CleanupPublisher interface {
	PublishStorageCleanup(ctx context.Context, msg mq.StorageCleanupMessage) error
}

type DirectDeleter interface {
	Delete(ctx context.Context, key string) error
}

// Relay 定期扫描 outbox_events 并将存储清理事件投递到 RabbitMQ；未配置 RabbitMQ 时自动降级为直接调用存储删除。
type Relay struct {
	store     OutboxStore
	publisher CleanupPublisher
	direct    DirectDeleter
	batchSize int
	now       func() time.Time
}

func NewRelay(store OutboxStore, publisher CleanupPublisher, direct DirectDeleter, batchSize int) *Relay {
	if batchSize <= 0 {
		batchSize = 100
	}
	return &Relay{
		store:     store,
		publisher: publisher,
		direct:    direct,
		batchSize: batchSize,
		now:       time.Now,
	}
}

func (r *Relay) RelayOnce(ctx context.Context) (sent int, failed int, err error) {
	if r == nil || r.store == nil {
		return 0, 0, nil
	}
	now := r.now()
	events, err := r.store.ClaimPendingEvents(ctx, now, r.batchSize)
	if err != nil {
		return 0, 0, err
	}
	for _, ev := range events {
		if ctx.Err() != nil {
			return sent, failed, ctx.Err()
		}
		var payload repository.StorageCleanupPayload
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil || payload.StorageKey == "" {
			_ = r.store.MarkSent(ctx, ev.ID, r.now())
			continue
		}
		var dispatchErr error
		if r.publisher != nil {
			dispatchErr = r.publisher.PublishStorageCleanup(ctx, mq.StorageCleanupMessage{
				EventID:    ev.EventID,
				StorageKey: payload.StorageKey,
				Reason:     payload.Reason,
			})
		} else if r.direct != nil {
			dispatchErr = r.direct.Delete(ctx, payload.StorageKey)
		}
		if dispatchErr != nil {
			failed++
			_ = r.store.MarkRetryOrFailed(ctx, ev, dispatchErr.Error(), r.now())
			continue
		}
		sent++
		_ = r.store.MarkSent(ctx, ev.ID, r.now())
	}
	return sent, failed, nil
}
