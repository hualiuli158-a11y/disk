package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
		if ev.EventType != model.OutboxEventTypeStorageCleanup {
			continue
		}
		var payload struct {
			repository.StorageCleanupPayload
			CamelKey string `json:"storageKey"`
		}
		dispatchErr := json.Unmarshal([]byte(ev.Payload), &payload)
		if payload.StorageKey == "" {
			payload.StorageKey = payload.CamelKey
		}
		if dispatchErr != nil || strings.TrimSpace(payload.StorageKey) == "" || strings.TrimSpace(ev.EventID) == "" ||
			(payload.CamelKey != "" && payload.CamelKey != payload.StorageKey) {
			dispatchErr = errors.New("invalid storage cleanup payload")
		} else if r.publisher != nil {
			dispatchErr = r.publisher.PublishStorageCleanup(ctx, mq.StorageCleanupMessage{
				EventID:    ev.EventID,
				StorageKey: payload.StorageKey,
				Reason:     payload.Reason,
			})
		} else if r.direct != nil {
			dispatchErr = r.direct.Delete(ctx, payload.StorageKey)
		} else {
			dispatchErr = errors.New("no cleanup dispatcher configured")
		}
		if dispatchErr != nil {
			failed++
			if e := r.store.MarkRetryOrFailed(ctx, ev, dispatchErr.Error(), r.now()); e != nil {
				return sent, failed, e
			}
			continue
		}
		if e := r.store.MarkSent(ctx, ev.ID, r.now()); e != nil {
			return sent, failed, e
		}
		sent++
	}
	return sent, failed, nil
}
