package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"testing"
	"time"

	"disk/internal/model"
	"disk/internal/storage"

	"github.com/redis/go-redis/v9"
)

type stubInstantRepo struct {
	physical *model.PhysicalFile
}

func (r *stubInstantRepo) FindPhysicalBySHA256(_ context.Context, sha string) (*model.PhysicalFile, error) {
	if r.physical != nil && r.physical.SHA256 == sha {
		return r.physical, nil
	}
	return nil, nil
}
func (r *stubInstantRepo) VerifyInstantTarget(context.Context, uint64, uint64, string) error {
	return nil
}
func (r *stubInstantRepo) CreateInstantFile(_ context.Context, userID, folderID uint64, name, _ string) (*model.File, *model.PhysicalFile, error) {
	return &model.File{
		ID: 99, UserID: userID, FolderID: folderID, Name: name, CreatedAt: time.Now().UTC(),
	}, r.physical, nil
}

type stubMemStorage struct {
	blobs map[string][]byte
}

func (s *stubMemStorage) Save(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.blobs[key] = b
	return nil
}
func (s *stubMemStorage) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.blobs[key])), nil
}
func (s *stubMemStorage) Delete(_ context.Context, key string) error {
	delete(s.blobs, key)
	return nil
}
func (s *stubMemStorage) List(context.Context, string) ([]storage.ObjectInfo, error) {
	return nil, nil
}

func TestInstantUploadService_ChallengeAndVerifyFlow(t *testing.T) {
	payload := bytes.Repeat([]byte("disk-pop-data-"), 400) // 5600 bytes
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	repo := &stubInstantRepo{
		physical: &model.PhysicalFile{ID: 7, SHA256: shaHex, Size: int64(len(payload)), StorageKey: "objects/blob1"},
	}
	store := &stubMemStorage{blobs: map[string][]byte{"objects/blob1": payload}}
	var typedNilRedis *redis.Client
	svc := NewInstantUploadService(repo, store, typedNilRedis, nil, nil)

	// 1. 首次探测 -> 返回 CHALLENGE，且区间严格位于 1 MiB 前缀内，JSON 契约兼容前端
	dec1, err := svc.ProbeOrComplete(context.Background(), InstantUploadInput{
		UserID: 1, FolderID: 10, Name: "report.pdf", SHA256: shaHex,
	})
	if err != nil || dec1.Status != "CHALLENGE" || dec1.Hit || !dec1.ChallengeRequired || dec1.Challenge == nil {
		t.Fatalf("expected CHALLENGE, got dec=%+v err=%v", dec1, err)
	}
	ch := dec1.Challenge
	if ch.Offset+int64(ch.Length) > MaxChallengePrefixBytes {
		t.Fatalf("challenge window exceeded 1 MiB: offset=%d len=%d", ch.Offset, ch.Length)
	}

	// 2. 计算正确 PoP 证明 -> 返回 HIT，且 file JSON 字段为 snake_case
	h := sha256.New()
	_, _ = h.Write(payload[ch.Offset : ch.Offset+int64(ch.Length)])
	_, _ = h.Write([]byte(ch.Nonce))
	proof := hex.EncodeToString(h.Sum(nil))

	dec2, err := svc.ProbeOrComplete(context.Background(), InstantUploadInput{
		UserID: 1, FolderID: 10, Name: "report.pdf", SHA256: shaHex,
		ChallengeToken: ch.Token, ProofSHA256: proof,
	})
	if err != nil || dec2.Status != "HIT" || !dec2.Hit || dec2.File == nil || dec2.File.ID != 99 || !dec2.File.InstantUpload {
		t.Fatalf("expected HIT with file ID 99, got dec=%+v err=%v", dec2, err)
	}

	rawJSON, err := json.Marshal(dec2)
	if err != nil {
		t.Fatalf("marshal decision failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal decision failed: %v", err)
	}
	if parsed["hit"] != true {
		t.Fatalf("expected hit=true in JSON, got %v", parsed["hit"])
	}
	fileMap, _ := parsed["file"].(map[string]any)
	if fileMap["id"] != float64(99) || fileMap["folder_id"] != float64(10) || fileMap["instant_upload"] != true {
		t.Fatalf("unexpected file JSON fields: %+v", fileMap)
	}

	// 3. 同一一次性 token 重放必须被拒绝
	_, err = svc.ProbeOrComplete(context.Background(), InstantUploadInput{
		UserID: 1, FolderID: 10, Name: "report.pdf", SHA256: shaHex,
		ChallengeToken: ch.Token, ProofSHA256: proof,
	})
	if err != ErrInstantChallengeInvalid {
		t.Fatalf("expected ErrInstantChallengeInvalid on replay, got %v", err)
	}
}
