package service

import (
	"context"
	"errors"
	"time"

	"disk/internal/concurrency"
	"disk/internal/model"
	"disk/internal/repository"
)

var (
	ErrTrashNotFound        = errors.New("回收站条目不存在")
	ErrTrashRestoreConflict = errors.New("恢复位置存在同名资源")
)

type TrashRepository interface {
	ListTrash(ctx context.Context, userID uint64, offset int, limit int) ([]model.TrashEntry, int64, error)
	ListExpiredTrashEntries(ctx context.Context, now time.Time, limit int) ([]model.TrashEntry, error)
	RestoreTrash(ctx context.Context, userID uint64, trashID uint64) (model.TrashRestoreDestination, error)
	PermanentlyDeleteTrash(ctx context.Context, userID uint64, trashID uint64) ([]string, error)
}

type TrashService struct {
	trash       TrashRepository
	objects     ObjectStorage
	asyncOutbox bool
	lock        *concurrency.DistributedLock
	quotaGuard  *concurrency.QuotaGuard
}

func NewTrashService(trash TrashRepository, objects ObjectStorage) *TrashService {
	return &TrashService{trash: trash, objects: objects}
}

func (s *TrashService) WithAsyncOutbox(enabled bool) *TrashService {
	s.asyncOutbox = enabled
	return s
}

func (s *TrashService) WithDistributedLock(lock *concurrency.DistributedLock) *TrashService {
	s.lock = lock
	return s
}

func (s *TrashService) WithQuotaGuard(quotaGuard *concurrency.QuotaGuard) *TrashService {
	s.quotaGuard = quotaGuard
	return s
}

type TrashItem struct {
	ID               uint64
	ResourceType     string
	ResourceID       uint64
	OriginalParentID *uint64
	Name             string
	TrashedAt        time.Time
	ExpiresAt        time.Time
}

type ListTrashOutput struct {
	Items      []TrashItem
	Page       int
	PageSize   int
	Total      int64
	TotalPages int64
}

func (s *TrashService) ListTrash(ctx context.Context, userID uint64, page int, pageSize int) (*ListTrashOutput, error) {
	if userID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if page == 0 {
		page = 1
	}
	if pageSize == 0 {
		pageSize = DefaultContentPageSize
	}
	maxInt := int(^uint(0) >> 1)
	if page < 1 || pageSize < 1 || pageSize > MaxContentPageSize || page > maxInt/pageSize {
		return nil, ErrInvalidContentQuery
	}
	entries, total, err := s.trash.ListTrash(ctx, userID, (page-1)*pageSize, pageSize)
	if err != nil {
		return nil, err
	}
	items := make([]TrashItem, 0, len(entries))
	for _, entry := range entries {
		items = append(items, TrashItem{
			ID: entry.ID, ResourceType: entry.ResourceType, ResourceID: entry.ResourceID,
			OriginalParentID: entry.OriginalParentID, Name: entry.Name,
			TrashedAt: entry.TrashedAt, ExpiresAt: entry.ExpiresAt,
		})
	}
	totalPages := int64(0)
	if total > 0 {
		totalPages = (total + int64(pageSize) - 1) / int64(pageSize)
	}
	return &ListTrashOutput{Items: items, Page: page, PageSize: pageSize, Total: total, TotalPages: totalPages}, nil
}

func (s *TrashService) RestoreTrash(ctx context.Context, userID uint64, trashID uint64) (model.TrashRestoreDestination, error) {
	if userID == 0 {
		return model.TrashRestoreDestination{}, ErrFolderUserNotFound
	}
	if trashID == 0 {
		return model.TrashRestoreDestination{}, ErrTrashNotFound
	}
	destination, err := s.trash.RestoreTrash(ctx, userID, trashID)
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		return model.TrashRestoreDestination{}, ErrFolderUserNotFound
	case errors.Is(err, repository.ErrTrashNotFound):
		return model.TrashRestoreDestination{}, ErrTrashNotFound
	case errors.Is(err, repository.ErrTrashRestoreConflict):
		return model.TrashRestoreDestination{}, ErrTrashRestoreConflict
	default:
		return destination, err
	}
}

type PermanentDeleteOutput struct {
	CleanupFailures int
}

func (s *TrashService) PermanentlyDeleteTrash(ctx context.Context, userID uint64, trashID uint64) (*PermanentDeleteOutput, error) {
	return s.permanentlyDeleteTrash(ctx, userID, trashID, true)
}

func (s *TrashService) permanentlyDeleteTrash(
	ctx context.Context,
	userID uint64,
	trashID uint64,
	detachObjectCleanup bool,
) (*PermanentDeleteOutput, error) {
	if userID == 0 {
		return nil, ErrFolderUserNotFound
	}
	if trashID == 0 {
		return nil, ErrTrashNotFound
	}
	keys, err := s.trash.PermanentlyDeleteTrash(ctx, userID, trashID)
	switch {
	case errors.Is(err, repository.ErrUserNotFound):
		return nil, ErrFolderUserNotFound
	case errors.Is(err, repository.ErrTrashNotFound):
		return nil, ErrTrashNotFound
	case err != nil:
		return nil, err
	}

	if s.quotaGuard != nil {
		_ = s.quotaGuard.Evict(ctx, userID)
	}
	output := &PermanentDeleteOutput{}
	deleteCtx := ctx
	if detachObjectCleanup {
		// 用户请求可能在数据库提交后断开；此时仍应尝试删除物理对象。
		deleteCtx = context.WithoutCancel(ctx)
	}
	if !s.asyncOutbox {
		for _, key := range keys {
			if err := s.objects.Delete(deleteCtx, key); err != nil {
				output.CleanupFailures++
			}
		}
	}
	return output, nil
}

type PurgeExpiredTrashResult struct {
	Candidates      int
	Deleted         int
	CleanupFailures int
	Failures        int
}

func (s *TrashService) PurgeExpiredTrash(ctx context.Context, now time.Time, limit int) (*PurgeExpiredTrashResult, error) {
	if s.lock != nil {
		token, acquired, err := s.lock.TryLock(ctx, "disk:job:lock:trash_expiration", 5*time.Minute)
		if err != nil || !acquired {
			return &PurgeExpiredTrashResult{}, err
		}
		defer func() { _ = s.lock.Unlock(context.WithoutCancel(ctx), "disk:job:lock:trash_expiration", token) }()
	}
	entries, err := s.trash.ListExpiredTrashEntries(ctx, now, limit)
	if err != nil {
		return nil, err
	}
	result := &PurgeExpiredTrashResult{Candidates: len(entries)}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 后台任务必须响应进程停机取消，不能沿用用户请求的脱离取消语义。
		output, err := s.permanentlyDeleteTrash(ctx, entry.UserID, entry.ID, false)
		if errors.Is(err, ErrTrashNotFound) {
			continue
		}
		if err != nil {
			result.Failures++
			continue
		}
		result.Deleted++
		result.CleanupFailures += output.CleanupFailures
	}
	return result, nil
}
