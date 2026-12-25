package outbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"disk/internal/model"
	"disk/internal/mq"
)

type stubOutboxStore struct {
	events   []model.OutboxEvent
	sentIDs  []uint64
	retryIDs []uint64
}

func (s *stubOutboxStore) ClaimPendingEvents(context.Context, time.Time, int) ([]model.OutboxEvent, error) {
	return s.events, nil
}
func (s *stubOutboxStore) MarkSent(_ context.Context, id uint64, _ time.Time) error {
	s.sentIDs = append(s.sentIDs, id)
	return nil
}
func (s *stubOutboxStore) MarkRetryOrFailed(_ context.Context, ev model.OutboxEvent, _ string, _ time.Time) error {
	s.retryIDs = append(s.retryIDs, ev.ID)
	return nil
}

type stubPublisher struct {
	failKey string
	msgs    []mq.StorageCleanupMessage
}

func (p *stubPublisher) PublishStorageCleanup(_ context.Context, msg mq.StorageCleanupMessage) error {
	if msg.StorageKey == p.failKey {
		return errors.New("broker timeout")
	}
	p.msgs = append(p.msgs, msg)
	return nil
}

func TestRelayOnce_DispatchesAndMarksRetryOnFailure(t *testing.T) {
	store := &stubOutboxStore{
		events: []model.OutboxEvent{
			{ID: 1, EventID: "e1", EventType: model.OutboxEventTypeStorageCleanup, Payload: `{"storage_key":"objects/ok","reason":"trash"}`},
			{ID: 2, EventID: "e2", EventType: model.OutboxEventTypeStorageCleanup, Payload: `{"storage_key":"objects/bad","reason":"trash"}`},
		},
	}
	pub := &stubPublisher{failKey: "objects/bad"}
	relay := NewRelay(store, pub, nil, 10)

	sent, failed, err := relay.RelayOnce(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sent != 1 || failed != 1 {
		t.Fatalf("expected sent=1 failed=1, got sent=%d failed=%d", sent, failed)
	}
	if len(store.sentIDs) != 1 || store.sentIDs[0] != 1 {
		t.Fatalf("expected event 1 marked sent, got %v", store.sentIDs)
	}
	if len(store.retryIDs) != 1 || store.retryIDs[0] != 2 {
		t.Fatalf("expected event 2 marked retry, got %v", store.retryIDs)
	}
}

func TestRelayValidatesPayloadAndLeavesForeignEventsAlone(t *testing.T) {
	const kind = model.OutboxEventTypeStorageCleanup
	store := &stubOutboxStore{events: []model.OutboxEvent{
		{ID: 1, EventType: "DELETE_STORAGE_OBJECT", EventID: "j", Payload: `{"storageKey":"blobs/x"}`},
		{ID: 2, EventType: kind, EventID: "b", Payload: "{}"},
		{ID: 3, EventType: kind, EventID: "c", Payload: `{"storageKey":"objects/c"}`},
		{ID: 4, EventType: kind, EventID: "d", Payload: `{"storageKey":"a","storage_key":"b"}`},
	}}
	pub := &stubPublisher{}
	sent, failed, err := NewRelay(store, pub, nil, 10).RelayOnce(context.Background())
	if err != nil || sent != 1 || failed != 2 || len(store.sentIDs) != 1 || store.sentIDs[0] != 3 || len(pub.msgs) != 1 || pub.msgs[0].StorageKey != "objects/c" {
		t.Fatalf("sent=%v failed=%v store=%+v err=%v", sent, failed, store, err)
	}
}
