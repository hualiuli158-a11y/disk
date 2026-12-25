package mq

import (
	"encoding/json"
	"testing"
)

func TestCleanupMessageNames(t *testing.T) {
	for _, raw := range []string{`{"eventId":"e","storageKey":"objects/1"}`, `{"event_id":"e","storage_key":"objects/1"}`} {
		var msg StorageCleanupMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil || msg.EventID != "e" || msg.StorageKey != "objects/1" {
			t.Fatalf("%s: %v %+v", raw, err, msg)
		}
	}
	var invalid StorageCleanupMessage
	if err := json.Unmarshal([]byte(`{"eventId":"e","storageKey":"a","storage_key":"b"}`), &invalid); err == nil {
		t.Fatal("ambiguous cleanup key accepted")
	}
}
