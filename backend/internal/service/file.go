package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"disk/internal/cache"
	"disk/internal/concurrency"
	"disk/internal/observability"
	"disk/internal/repository"
	"disk/internal/storage"
)

const (
	DefaultMaxUploadSize       int64 = 1 << 30         // 1 GiB
	DefaultMaxEditableTextSize int64 = 5 * 1024 * 1024 // 5 MiB
)

var (
	ErrInvalidFileName      = errors.New("文件名不合法")
	ErrUploadFolderNotFound = errors.New("上传目录不存在")
	ErrFileAlreadyExists    = errors.New("同名文件已存在")
	ErrFileTooLarge         = errors.New("文件超过上传大小限制")
	ErrFileFolderNotFound   = errors.New("目录不存在")
	ErrFileNotFound         = errors.New("文件不存在")
	ErrQuotaExceeded        = errors.New("存储额度不足")
	ErrInvalidTextContent   = errors.New("文件内容不是有效的 UTF-8 文本")
	ErrFileContentTooLarge  = errors.New("文件超过在线编辑大小限制")
	ErrInvalidFileVersion   = errors.New("文件版本无效")
	ErrFileVersionConflict  = errors.New("文件已被其他操作修改")
	ErrUploadSizeMismatch   = errors.New("上传内容大小与声明不一致")
)

type StorageCleanupOutboxWriter interface {
	WriteStorageCleanupEvent(ctx context.Context, storageKey, reason string) error
}

type UploadFileService struct {
	files         UploadFileRepository
	objects       ObjectStorage
	maxUploadSize int64
	quotaGuard    *concurrency.QuotaGuard
	outboxWriter  StorageCleanupOutboxWriter
	metrics       *observability.DiskMetrics
}

func NewUploadFileService(files UploadFileRepository, objects ObjectStorage, maxUploadSize int64) *UploadFileService {
	if maxUploadSize <= 0 {
		maxUploadSize = DefaultMaxUploadSize
	}
	return &UploadFileService{files: files, objects: objects, maxUploadSize: maxUploadSize}
}

func (s *UploadFileService) WithGovernance(
	quotaGuard *concurrency.QuotaGuard,
	outboxWriter StorageCleanupOutboxWriter,
	metrics *observability.DiskMetrics,
) *UploadFileService {
	s.quotaGuard = quotaGuard
	s.outboxWriter = outboxWriter
	s.metrics = metrics
	return s
}

func (s *UploadFileService) compensateStorageDelete(ctx context.Context, storageKey, reason string) {
	if err := s.objects.Delete(context.WithoutCancel(ctx), storageKey); err != nil && s.outboxWriter != nil {
		_ = s.outboxWriter.WriteStorageCleanupEvent(context.WithoutCancel(ctx), storageKey, reason)
	}
}

type UploadFileInput struct {
	UserID          uint64
	FolderID        uint64
	Name            string
	Content         io.Reader
	DeclaredSize    int64
	HasDeclaredSize bool
}

type UploadFileOutput struct {
	ID            uint64    `json:"id"`
	FolderID      uint64    `json:"folder_id"`
	Name          string    `json:"name"`
	Size          int64     `json:"size"`
	SHA256        string    `json:"sha256"`
	CreatedAt     time.Time `json:"created_at"`
	InstantUpload bool      `json:"instant_upload,omitempty"`
}

func (s *UploadFileService) UploadFile(ctx context.Context, input UploadFileInput) (*UploadFileOutput, error) {
	if input.UserID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if input.FolderID == 0 {
		return nil, ErrUploadFolderNotFound
	}
	name, err := normalizeFileName(input.Name)
	if err != nil {
		return nil, err
	}
	if input.Content == nil {
		return nil, ErrInvalidFileName
	}

	storageKey, err := newStorageKey()
	if err != nil {
		return nil, fmt.Errorf("generate storage key: %w", err)
	}

	hasher := sha256.New()
	limited := &io.LimitedReader{R: input.Content, N: s.maxUploadSize + 1}
	counter := &countingHashReader{reader: limited, hasher: hasher}
	putStart := time.Now()
	if err := s.objects.Save(ctx, storageKey, counter); err != nil {
		s.metrics.ObserveStoragePut(time.Since(putStart))
		s.metrics.RecordUpload(false, false)
		var maxBytesError *http.MaxBytesError
		if errors.Is(err, storage.ErrTooLarge) || errors.As(err, &maxBytesError) {
			return nil, ErrFileTooLarge
		}
		return nil, fmt.Errorf("save upload object: %w", err)
	}
	s.metrics.ObserveStoragePut(time.Since(putStart))
	if counter.size > s.maxUploadSize {
		s.compensateStorageDelete(ctx, storageKey, "upload_too_large")
		s.metrics.RecordUpload(false, false)
		return nil, ErrFileTooLarge
	}
	if input.HasDeclaredSize && counter.size != input.DeclaredSize {
		s.compensateStorageDelete(ctx, storageKey, "upload_size_mismatch")
		s.metrics.RecordUpload(false, false)
		return nil, ErrUploadSizeMismatch
	}

	sha256Value := hex.EncodeToString(hasher.Sum(nil))
	logical, physical, physicalCreated, err := s.files.CreateUploadedFile(
		ctx,
		input.UserID,
		input.FolderID,
		name,
		sha256Value,
		counter.size,
		storageKey,
	)
	if err != nil {
		s.compensateStorageDelete(ctx, storageKey, "upload_commit_failed")
		s.metrics.RecordUpload(false, false)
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
	if !physicalCreated {
		// 数据库复用了已有物理文件，候选对象已无引用；同步清理失败时写入 Outbox 异步兜底。
		s.compensateStorageDelete(ctx, storageKey, "upload_dedup_duplicate")
	}
	if s.quotaGuard != nil {
		_ = s.quotaGuard.Evict(ctx, input.UserID)
	}
	s.metrics.RecordUpload(true, false)

	return &UploadFileOutput{
		ID:        logical.ID,
		FolderID:  logical.FolderID,
		Name:      logical.Name,
		Size:      physical.Size,
		SHA256:    physical.SHA256,
		CreatedAt: logical.CreatedAt,
	}, nil
}

type UpdateFileContentService struct {
	files       UpdateFileContentRepository
	objects     ObjectStorage
	maxTextSize int64
	metaCache   *cache.FileMetadataCache
	quotaGuard  *concurrency.QuotaGuard
}

func (s *UpdateFileContentService) WithCache(metaCache *cache.FileMetadataCache) *UpdateFileContentService {
	s.metaCache = metaCache
	return s
}

func (s *UpdateFileContentService) WithQuotaGuard(quotaGuard *concurrency.QuotaGuard) *UpdateFileContentService {
	s.quotaGuard = quotaGuard
	return s
}

func NewUpdateFileContentService(files UpdateFileContentRepository, objects ObjectStorage, maxTextSize int64) *UpdateFileContentService {
	if maxTextSize <= 0 {
		maxTextSize = DefaultMaxEditableTextSize
	}
	return &UpdateFileContentService{files: files, objects: objects, maxTextSize: maxTextSize}
}

type UpdateFileContentInput struct {
	CreateVersion  bool
	UserID         uint64
	FileID         uint64
	ExpectedSHA256 string
	Content        io.Reader
}

type UpdateFileContentOutput struct {
	ID        uint64
	Name      string
	Size      int64
	SHA256    string
	UpdatedAt time.Time
}

func (s *UpdateFileContentService) UpdateFileContent(ctx context.Context, input UpdateFileContentInput) (*UpdateFileContentOutput, error) {
	if input.UserID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if input.FileID == 0 {
		return nil, ErrFileNotFound
	}
	expectedSHA256, err := normalizeSHA256(input.ExpectedSHA256)
	if err != nil {
		return nil, err
	}
	if input.Content == nil {
		return nil, ErrInvalidTextContent
	}

	content, err := io.ReadAll(io.LimitReader(input.Content, s.maxTextSize+1))
	if err != nil {
		return nil, fmt.Errorf("read updated file content: %w", err)
	}
	if int64(len(content)) > s.maxTextSize {
		return nil, ErrFileContentTooLarge
	}
	if !utf8.Valid(content) {
		return nil, ErrInvalidTextContent
	}

	digest := sha256.Sum256(content)
	sha256Value := hex.EncodeToString(digest[:])
	storageKey, err := newStorageKey()
	if err != nil {
		return nil, fmt.Errorf("generate storage key: %w", err)
	}
	if err := s.objects.Save(ctx, storageKey, bytes.NewReader(content)); err != nil {
		if errors.Is(err, storage.ErrTooLarge) {
			return nil, ErrFileContentTooLarge
		}
		return nil, fmt.Errorf("save updated file object: %w", err)
	}

	logical, physical, physicalCreated, err := s.files.ReplaceFileContent(
		ctx,
		input.UserID,
		input.FileID,
		expectedSHA256,
		sha256Value,
		int64(len(content)),
		storageKey,
		input.CreateVersion,
	)
	if err != nil {
		_ = s.objects.Delete(context.WithoutCancel(ctx), storageKey)
		switch {
		case errors.Is(err, repository.ErrUserNotFound):
			return nil, ErrFolderUserNotFound
		case errors.Is(err, repository.ErrFileNotFound):
			return nil, ErrFileNotFound
		case errors.Is(err, repository.ErrFileVersionConflict):
			return nil, ErrFileVersionConflict
		case errors.Is(err, repository.ErrQuotaExceeded):
			return nil, ErrQuotaExceeded
		default:
			return nil, err
		}
	}
	if logical == nil || physical == nil {
		_ = s.objects.Delete(context.WithoutCancel(ctx), storageKey)
		return nil, errors.New("updated file metadata is missing")
	}
	if !physicalCreated {
		_ = s.objects.Delete(context.WithoutCancel(ctx), storageKey)
	}

	if s.quotaGuard != nil {
		_ = s.quotaGuard.Evict(ctx, input.UserID)
	}
	s.metaCache.Evict(ctx, logical.ID)
	return &UpdateFileContentOutput{
		ID:        logical.ID,
		Name:      logical.Name,
		Size:      physical.Size,
		SHA256:    physical.SHA256,
		UpdatedAt: logical.UpdatedAt,
	}, nil
}

func normalizeSHA256(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if len(normalized) != sha256.Size*2 {
		return "", ErrInvalidFileVersion
	}
	if _, err := hex.DecodeString(normalized); err != nil {
		return "", ErrInvalidFileVersion
	}
	return normalized, nil
}

func normalizeFileName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" ||
		name == "." ||
		name == ".." ||
		strings.ContainsAny(name, `/\`) ||
		strings.ContainsRune(name, '\x00') ||
		utf8.RuneCountInString(name) > 255 {
		return "", ErrInvalidFileName
	}
	for _, character := range name {
		if character < 0x20 || character == 0x7f {
			return "", ErrInvalidFileName
		}
	}
	return name, nil
}

func newStorageKey() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	value := hex.EncodeToString(random)
	return "objects/" + value[:2] + "/" + value, nil
}

type countingHashReader struct {
	reader io.Reader
	hasher hash.Hash
	size   int64
}

type ListFilesService struct {
	files ListFilesRepository
}

func NewListFilesService(files ListFilesRepository) *ListFilesService {
	return &ListFilesService{files: files}
}

type FileListItem struct {
	ID        uint64
	FolderID  uint64
	Name      string
	Size      int64
	SHA256    string
	CreatedAt time.Time
}

type ListFilesOutput struct {
	FolderID uint64
	Files    []FileListItem
}

func (s *ListFilesService) ListFiles(ctx context.Context, userID uint64, folderID uint64) (*ListFilesOutput, error) {
	if userID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if folderID == 0 {
		return nil, ErrFileFolderNotFound
	}

	files, err := s.files.ListFiles(ctx, userID, folderID)
	switch {
	case errors.Is(err, repository.ErrFileFolderNotFound):
		return nil, ErrFileFolderNotFound
	case err != nil:
		return nil, err
	}

	items := make([]FileListItem, 0, len(files))
	for _, file := range files {
		items = append(items, FileListItem{
			ID:        file.ID,
			FolderID:  file.FolderID,
			Name:      file.Name,
			Size:      file.PhysicalFile.Size,
			SHA256:    file.PhysicalFile.SHA256,
			CreatedAt: file.CreatedAt,
		})
	}

	return &ListFilesOutput{FolderID: folderID, Files: items}, nil
}

type DownloadFileService struct {
	files     DownloadFileRepository
	objects   ObjectStorage
	metaCache *cache.FileMetadataCache
}

func NewDownloadFileService(files DownloadFileRepository, objects ObjectStorage) *DownloadFileService {
	return &DownloadFileService{files: files, objects: objects}
}

func (s *DownloadFileService) WithCache(metaCache *cache.FileMetadataCache) *DownloadFileService {
	s.metaCache = metaCache
	return s
}

type DownloadFileOutput struct {
	Name      string
	Size      int64
	SHA256    string
	UpdatedAt time.Time
	Content   io.ReadCloser
}

// GetDownloadMeta 先核实文件状态，再复用物理对象元数据。
func (s *DownloadFileService) GetDownloadMeta(ctx context.Context, userID uint64, fileID uint64) (*cache.FileDownloadMeta, error) {
	if userID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if fileID == 0 {
		return nil, ErrFileNotFound
	}
	file, err := s.files.FindDownloadState(ctx, userID, fileID)
	if errors.Is(err, repository.ErrFileNotFound) {
		return nil, ErrFileNotFound
	}
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, ErrFileNotFound
	}
	load := func(loadCtx context.Context) (*cache.FileDownloadMeta, error) {
		physical, e := s.files.FindDownloadPhysical(loadCtx, file.PhysicalFileID)
		if errors.Is(e, repository.ErrFileNotFound) {
			return nil, ErrFileNotFound
		}
		if e != nil {
			return nil, e
		}
		if physical == nil || physical.StorageKey == "" {
			return nil, ErrFileNotFound
		}
		return &cache.FileDownloadMeta{FileID: fileID, UserID: userID, PhysicalID: file.PhysicalFileID,
			Size: physical.Size, SHA256: physical.SHA256, StorageKey: physical.StorageKey}, nil
	}
	meta, err := s.metaCache.GetOrLoad(ctx, fileID, load)
	if err != nil {
		return nil, err
	}
	// 跨节点失效延迟或旧读回填时，不能让旧内容参与 ETag 协商。
	if meta == nil || meta.UserID != userID || meta.PhysicalID != file.PhysicalFileID {
		s.metaCache.Evict(ctx, fileID)
		meta, err = load(ctx)
		if err != nil {
			return nil, err
		}
	}
	meta.FolderID = file.FolderID
	meta.Name = file.Name
	meta.UpdatedAt = file.UpdatedAt
	return meta, nil
}

func (s *DownloadFileService) OpenDownloadStream(ctx context.Context, meta *cache.FileDownloadMeta) (io.ReadCloser, error) {
	if meta == nil || meta.StorageKey == "" {
		return nil, ErrFileNotFound
	}
	content, err := s.objects.Open(ctx, meta.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("open physical object %s: %w", meta.StorageKey, err)
	}
	return content, nil
}

func (s *DownloadFileService) DownloadFile(ctx context.Context, userID uint64, fileID uint64) (*DownloadFileOutput, error) {
	meta, err := s.GetDownloadMeta(ctx, userID, fileID)
	if err != nil {
		return nil, err
	}
	content, err := s.OpenDownloadStream(ctx, meta)
	if err != nil {
		return nil, err
	}
	return &DownloadFileOutput{
		Name:      meta.Name,
		Size:      meta.Size,
		SHA256:    meta.SHA256,
		UpdatedAt: meta.UpdatedAt,
		Content:   content,
	}, nil
}

type DeleteFileService struct {
	files     DeleteFileRepository
	now       func() time.Time
	metaCache *cache.FileMetadataCache
}

func (s *DeleteFileService) WithCache(metaCache *cache.FileMetadataCache) *DeleteFileService {
	s.metaCache = metaCache
	return s
}

func NewDeleteFileService(files DeleteFileRepository) *DeleteFileService {
	return &DeleteFileService{files: files, now: time.Now}
}

func (s *DeleteFileService) DeleteFile(ctx context.Context, userID uint64, fileID uint64) error {
	if userID == 0 {
		return ErrFolderUserNotFound
	}
	if fileID == 0 {
		return ErrFileNotFound
	}

	now := s.now()
	err := s.files.TrashFile(ctx, userID, fileID, now, now.Add(DefaultTrashRetention))
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		return ErrFolderUserNotFound
	case errors.Is(err, repository.ErrFileNotFound):
		return ErrFileNotFound
	case err != nil:
		return err
	default:
		s.metaCache.Evict(ctx, fileID)
		return nil
	}
}

type RenameFileService struct {
	files     RenameFileRepository
	metaCache *cache.FileMetadataCache
}

func (s *RenameFileService) WithCache(metaCache *cache.FileMetadataCache) *RenameFileService {
	s.metaCache = metaCache
	return s
}

func NewRenameFileService(files RenameFileRepository) *RenameFileService {
	return &RenameFileService{files: files}
}

type RenameFileInput struct {
	UserID uint64
	FileID uint64
	Name   string
}

type RenameFileOutput struct {
	ID   uint64
	Name string
}

func (s *RenameFileService) RenameFile(ctx context.Context, input RenameFileInput) (*RenameFileOutput, error) {
	if input.UserID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if input.FileID == 0 {
		return nil, ErrFileNotFound
	}
	name, err := normalizeFileName(input.Name)
	if err != nil {
		return nil, err
	}

	err = s.files.RenameFile(ctx, input.UserID, input.FileID, name)
	switch {
	case errors.Is(err, repository.ErrFileNotFound):
		return nil, ErrFileNotFound
	case errors.Is(err, repository.ErrFileAlreadyExists):
		return nil, ErrFileAlreadyExists
	case err != nil:
		return nil, err
	}

	s.metaCache.Evict(ctx, input.FileID)
	return &RenameFileOutput{ID: input.FileID, Name: name}, nil
}

type MoveFileService struct {
	files     MoveFileRepository
	metaCache *cache.FileMetadataCache
}

func (s *MoveFileService) WithCache(metaCache *cache.FileMetadataCache) *MoveFileService {
	s.metaCache = metaCache
	return s
}

func NewMoveFileService(files MoveFileRepository) *MoveFileService {
	return &MoveFileService{files: files}
}

type MoveFileInput struct {
	UserID   uint64
	FileID   uint64
	FolderID uint64
}

type MoveFileOutput struct {
	ID       uint64
	FolderID uint64
}

func (s *MoveFileService) MoveFile(ctx context.Context, input MoveFileInput) (*MoveFileOutput, error) {
	if input.UserID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if input.FileID == 0 {
		return nil, ErrFileNotFound
	}
	if input.FolderID == 0 {
		return nil, ErrFileFolderNotFound
	}

	err := s.files.MoveFile(ctx, input.UserID, input.FileID, input.FolderID)
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		return nil, ErrFolderUserNotFound
	case errors.Is(err, repository.ErrFileNotFound):
		return nil, ErrFileNotFound
	case errors.Is(err, repository.ErrFileFolderNotFound):
		return nil, ErrFileFolderNotFound
	case errors.Is(err, repository.ErrFileAlreadyExists):
		return nil, ErrFileAlreadyExists
	case err != nil:
		return nil, err
	}

	s.metaCache.Evict(ctx, input.FileID)
	return &MoveFileOutput{ID: input.FileID, FolderID: input.FolderID}, nil
}

func (r *countingHashReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if n > 0 {
		_, _ = r.hasher.Write(buffer[:n])
		r.size += int64(n)
	}
	return n, err
}
