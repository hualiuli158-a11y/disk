package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"time"

	"disk/internal/concurrency"
	"disk/internal/model"
	"disk/internal/observability"
	"disk/internal/repository"

	"github.com/redis/go-redis/v9"
)

const (
	MaxChallengePrefixBytes int64 = 1024 * 1024 // 1 MiB 上限，阻断深偏移流式空读放大
	MaxInstantProbesPerMin        = 30
	instantChallengeTTL           = 60 * time.Second
	instantRateWindow             = 60 * time.Second
	minChallengeSliceBytes  int64 = 1024
	maxChallengeSliceBytes  int64 = 4096
	magicHeaderSkipBytes    int64 = 64
	instantPopRedisPrefix         = "disk:instant:pop:"
	instantRLRedisPrefix          = "disk:instant:ratelimit:"
)

var (
	ErrInstantProbeRateLimited = errors.New("秒传探测过于频繁，请稍后再试")
	ErrInstantChallengeInvalid = errors.New("秒传挑战凭证无效或已过期")
	ErrInstantProofInvalid     = errors.New("秒传持有性校验失败")
	ErrInvalidSHA256           = errors.New("非法的 SHA-256 摘要")
)

type InstantUploadRepository interface {
	FindPhysicalBySHA256(ctx context.Context, sha256Value string) (*model.PhysicalFile, error)
	VerifyInstantTarget(ctx context.Context, userID, folderID uint64, name string) error
	CreateInstantFile(ctx context.Context, userID, folderID uint64, name, sha256Value string) (*model.File, *model.PhysicalFile, error)
}

type ChallengeView struct {
	Token  string `json:"token"`
	Offset int64  `json:"offset"`
	Length int    `json:"length"`
	Nonce  string `json:"nonce"`
}

type InstantUploadDecision struct {
	Status            string            `json:"status"` // MISS | CHALLENGE | HIT
	Hit               bool              `json:"hit"`
	ChallengeRequired bool              `json:"challenge_required,omitempty"`
	Challenge         *ChallengeView    `json:"challenge,omitempty"`
	File              *UploadFileOutput `json:"file,omitempty"`
}

type InstantUploadInput struct {
	UserID         uint64
	FolderID       uint64
	Name           string
	SHA256         string
	ChallengeToken string
	ProofSHA256    string
}

type storedChallenge struct {
	UserID    uint64    `json:"user_id"`
	SHA256    string    `json:"sha256"`
	Offset    int64     `json:"offset"`
	Length    int       `json:"length"`
	Nonce     string    `json:"nonce"`
	ExpiresAt time.Time `json:"expires_at"`
}

type localRateEntry struct {
	count     int
	expiresAt time.Time
}

// InstantUploadService 实现对齐 disk-java 的 PoP 持有性挑战秒传服务。
type InstantUploadService struct {
	repo       InstantUploadRepository
	objects    ObjectStorage
	redis      redis.UniversalClient
	quotaGuard *concurrency.QuotaGuard
	metrics    *observability.DiskMetrics

	mu       sync.Mutex
	localPop map[string]storedChallenge
	localRL  map[uint64]localRateEntry
}

func NewInstantUploadService(
	repo InstantUploadRepository,
	objects ObjectStorage,
	redisClient redis.UniversalClient,
	quotaGuard *concurrency.QuotaGuard,
	metrics *observability.DiskMetrics,
) *InstantUploadService {
	return &InstantUploadService{
		repo:       repo,
		objects:    objects,
		redis:      concurrency.NormalizeRedisClient(redisClient),
		quotaGuard: quotaGuard,
		metrics:    metrics,
		localPop:   make(map[string]storedChallenge),
		localRL:    make(map[uint64]localRateEntry),
	}
}

func (s *InstantUploadService) ProbeOrComplete(ctx context.Context, input InstantUploadInput) (*InstantUploadDecision, error) {
	if input.UserID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if err := s.assertRateLimit(ctx, input.UserID); err != nil {
		return nil, err
	}
	name, err := normalizeFileName(input.Name)
	if err != nil {
		return nil, err
	}
	sha, err := normalizeSHA256(input.SHA256)
	if err != nil {
		return nil, ErrInvalidSHA256
	}
	if err := s.repo.VerifyInstantTarget(ctx, input.UserID, input.FolderID, name); err != nil {
		switch {
		case errors.Is(err, repository.ErrUserNotFound):
			return nil, ErrFolderUserNotFound
		case errors.Is(err, repository.ErrFileFolderNotFound):
			return nil, ErrUploadFolderNotFound
		case errors.Is(err, repository.ErrFileAlreadyExists):
			return nil, ErrFileAlreadyExists
		default:
			return nil, err
		}
	}

	physical, err := s.repo.FindPhysicalBySHA256(ctx, sha)
	if err != nil {
		return nil, err
	}
	if physical == nil {
		return &InstantUploadDecision{Status: "MISS", Hit: false}, nil
	}

	token := strings.TrimSpace(input.ChallengeToken)
	if token == "" {
		view, err := s.issueChallenge(ctx, input.UserID, sha, physical.Size)
		if err != nil {
			return nil, err
		}
		return &InstantUploadDecision{
			Status:            "CHALLENGE",
			Hit:               false,
			ChallengeRequired: true,
			Challenge:         view,
		}, nil
	}

	if err := s.verifyProof(ctx, input.UserID, sha, physical.StorageKey, token, input.ProofSHA256); err != nil {
		return nil, err
	}

	logical, committedPhysical, err := s.repo.CreateInstantFile(ctx, input.UserID, input.FolderID, name, sha)
	if err != nil {
		if errors.Is(err, repository.ErrPhysicalObjectEvicted) {
			return &InstantUploadDecision{Status: "MISS", Hit: false}, nil
		}
		s.metrics.RecordUpload(false, true)
		switch {
		case errors.Is(err, repository.ErrUserNotFound):
			return nil, ErrFolderUserNotFound
		case errors.Is(err, repository.ErrFileFolderNotFound):
			return nil, ErrUploadFolderNotFound
		case errors.Is(err, repository.ErrFileAlreadyExists):
			return nil, ErrFileAlreadyExists
		case errors.Is(err, repository.ErrQuotaExceeded):
			return nil, ErrQuotaExceeded
		default:
			return nil, err
		}
	}

	if s.quotaGuard != nil {
		_ = s.quotaGuard.Evict(ctx, input.UserID)
	}
	s.metrics.RecordUpload(true, true)
	return &InstantUploadDecision{
		Status: "HIT",
		Hit:    true,
		File: &UploadFileOutput{
			ID:            logical.ID,
			FolderID:      logical.FolderID,
			Name:          logical.Name,
			Size:          committedPhysical.Size,
			SHA256:        committedPhysical.SHA256,
			CreatedAt:     logical.CreatedAt,
			InstantUpload: true,
		},
	}, nil
}

func (s *InstantUploadService) assertRateLimit(ctx context.Context, userID uint64) error {
	if s.redis != nil {
		key := fmt.Sprintf("%s%d", instantRLRedisPrefix, userID)
		count, err := s.redis.Incr(ctx, key).Result()
		if err == nil {
			if count == 1 {
				_ = s.redis.Expire(ctx, key, instantRateWindow).Err()
			}
			if count > MaxInstantProbesPerMin {
				return ErrInstantProbeRateLimited
			}
			return nil
		}
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.localRL[userID]
	if now.After(entry.expiresAt) {
		entry = localRateEntry{count: 0, expiresAt: now.Add(instantRateWindow)}
	}
	entry.count++
	s.localRL[userID] = entry
	if entry.count > MaxInstantProbesPerMin {
		return ErrInstantProbeRateLimited
	}
	return nil
}

func (s *InstantUploadService) issueChallenge(ctx context.Context, userID uint64, sha string, size int64) (*ChallengeView, error) {
	offset, length := pickChallengeSlice(size)
	token := randomHex(16)
	nonce := randomHex(16)
	record := storedChallenge{
		UserID:    userID,
		SHA256:    sha,
		Offset:    offset,
		Length:    length,
		Nonce:     nonce,
		ExpiresAt: time.Now().Add(instantChallengeTTL),
	}
	if s.redis != nil {
		raw, _ := json.Marshal(record)
		if err := s.redis.Set(ctx, instantPopRedisPrefix+token, raw, instantChallengeTTL).Err(); err != nil {
			s.saveLocalChallenge(token, record)
		}
	} else {
		s.saveLocalChallenge(token, record)
	}
	return &ChallengeView{
		Token:  token,
		Offset: offset,
		Length: length,
		Nonce:  nonce,
	}, nil
}

func (s *InstantUploadService) verifyProof(ctx context.Context, userID uint64, sha, storageKey, token, proof string) error {
	record, ok := s.consumeChallenge(ctx, token)
	if !ok || time.Now().After(record.ExpiresAt) {
		return ErrInstantChallengeInvalid
	}
	if record.UserID != userID || record.SHA256 != sha {
		return ErrInstantChallengeInvalid
	}
	normalizedProof, err := normalizeSHA256(proof)
	if err != nil {
		return ErrInstantProofInvalid
	}

	sliceBytes, err := s.readObjectSlice(ctx, storageKey, record.Offset, record.Length)
	if err != nil {
		return fmt.Errorf("read storage slice for pop verification: %w", err)
	}
	h := sha256.New()
	_, _ = h.Write(sliceBytes)
	_, _ = h.Write([]byte(record.Nonce))
	expected := hex.EncodeToString(h.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(expected), []byte(normalizedProof)) != 1 {
		return ErrInstantProofInvalid
	}
	return nil
}

func (s *InstantUploadService) readObjectSlice(ctx context.Context, storageKey string, offset int64, length int) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	reader, err := s.objects.Open(ctx, storageKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()

	if offset > 0 {
		if _, err := io.CopyN(io.Discard, reader, offset); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *InstantUploadService) consumeChallenge(ctx context.Context, token string) (storedChallenge, bool) {
	if s.redis != nil {
		key := instantPopRedisPrefix + token
		raw, err := s.redis.GetDel(ctx, key).Bytes()
		if err == nil && len(raw) > 0 {
			var rec storedChallenge
			if json.Unmarshal(raw, &rec) == nil {
				return rec, true
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.localPop[token]
	if ok {
		delete(s.localPop, token)
	}
	return rec, ok
}

func (s *InstantUploadService) saveLocalChallenge(token string, rec storedChallenge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.localPop) > 10000 {
		now := time.Now()
		for k, v := range s.localPop {
			if now.After(v.ExpiresAt) {
				delete(s.localPop, k)
			}
		}
	}
	s.localPop[token] = rec
}

func pickChallengeSlice(size int64) (int64, int) {
	if size <= 0 {
		return 0, 0
	}
	windowEnd := min(size, MaxChallengePrefixBytes)
	if windowEnd <= minChallengeSliceBytes {
		return 0, int(windowEnd)
	}
	startMin := int64(0)
	if windowEnd-magicHeaderSkipBytes >= minChallengeSliceBytes {
		startMin = magicHeaderSkipBytes
	}
	maxLen := min(maxChallengeSliceBytes, windowEnd-startMin)
	sliceLen := minChallengeSliceBytes
	if maxLen > minChallengeSliceBytes {
		sliceLen += cryptoRandInt64(maxLen - minChallengeSliceBytes + 1)
	}
	maxOffset := windowEnd - sliceLen
	offset := startMin
	if maxOffset > startMin {
		offset += cryptoRandInt64(maxOffset - startMin + 1)
	}
	return offset, int(sliceLen)
}

func cryptoRandInt64(maxExclusive int64) int64 {
	if maxExclusive <= 1 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(maxExclusive))
	if err != nil {
		return 0
	}
	return n.Int64()
}

func randomHex(numBytes int) string {
	raw := make([]byte, numBytes)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}
