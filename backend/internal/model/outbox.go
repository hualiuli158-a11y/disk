package model

import "time"

const (
	OutboxStatusPending = "PENDING"
	OutboxStatusSent    = "SENT"
	OutboxStatusFailed  = "FAILED"

	OutboxEventTypeStorageCleanup = "STORAGE_CLEANUP"
)

// OutboxEvent 对应 outbox_events 表，用于本地消息表模式保障 DB 与对象存储清理的最终一致性。
type OutboxEvent struct {
	ID          uint64    `gorm:"primaryKey;autoIncrement;column:id"`
	EventID     string    `gorm:"size:64;not null;uniqueIndex:uk_outbox_event_id;column:event_id"`
	EventType   string    `gorm:"size:64;not null;column:event_type"`
	Payload     string    `gorm:"type:text;not null;column:payload"`
	Status      string    `gorm:"size:16;not null;default:PENDING;column:status"`
	RetryCount  int       `gorm:"not null;default:0;column:retry_count"`
	NextRetryAt time.Time `gorm:"type:datetime(3);not null;column:next_retry_at"`
	LastError   *string   `gorm:"size:512;column:last_error"`
	CreatedAt   time.Time `gorm:"type:datetime(3);not null;column:created_at"`
	UpdatedAt   time.Time `gorm:"type:datetime(3);not null;column:updated_at"`
}

func (OutboxEvent) TableName() string {
	return "outbox_events"
}
