package repository

import (
	"context"
	"errors"
	"fmt"

	"disk/internal/database"
	"disk/internal/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrPhysicalObjectEvicted = errors.New("物理对象已被回收")

func (r *FilesRepository) FindPhysicalBySHA256(ctx context.Context, sha256Value string) (*model.PhysicalFile, error) {
	var physical model.PhysicalFile
	err := r.db.WithContext(ctx).Where("sha256 = ?", sha256Value).First(&physical).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find physical file by sha256: %w", err)
	}
	return &physical, nil
}

func (r *FilesRepository) VerifyInstantTarget(ctx context.Context, userID, folderID uint64, name string) error {
	var user model.User
	if err := r.db.WithContext(ctx).Select("id").Where("id = ?", userID).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrUserNotFound
		}
		return err
	}
	var folder model.Folder
	if err := r.db.WithContext(ctx).Select("id").Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrFileFolderNotFound
		}
		return err
	}
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.File{}).
		Where("user_id = ? AND folder_id = ? AND name = ?", userID, folderID, name).
		Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrFileAlreadyExists
	}
	return nil
}

// CreateInstantFile 在短事务内以 FOR UPDATE 锁定已有物理对象行并原子扣减配额，配合死锁指数退避重试。
// 若挑战期间物理对象已被彻底回收，返回 ErrPhysicalObjectEvicted 由上层安全回退为 MISS。
func (r *FilesRepository) CreateInstantFile(
	ctx context.Context,
	userID, folderID uint64,
	name, sha256Value string,
) (*model.File, *model.PhysicalFile, error) {
	var logical model.File
	var physical model.PhysicalFile

	err := database.WithDeadlockRetry(ctx, database.DefaultDeadlockMaxAttempts, func() error {
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 与普通上传、目录删除保持一致，先锁用户，再检查目录和物理对象。
			if err := lockMutationUser(tx, userID); err != nil {
				return err
			}
			physical = model.PhysicalFile{}
			if err := tx.
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("sha256 = ?", sha256Value).
				First(&physical).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrPhysicalObjectEvicted
				}
				return fmt.Errorf("lock physical file for instant upload: %w", err)
			}

			// 2. 校验目录归属
			var folder model.Folder
			if err := tx.Select("id").Where("id = ? AND user_id = ?", folderID, userID).First(&folder).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrFileFolderNotFound
				}
				return fmt.Errorf("find instant upload folder %d: %w", folderID, err)
			}

			// 3. 原子条件扣减配额
			quotaUpdate := tx.Model(&model.User{}).
				Where("id = ? AND used_quota + ? <= quota_limit", userID, physical.Size).
				UpdateColumn("used_quota", gorm.Expr("used_quota + ?", physical.Size))
			if quotaUpdate.Error != nil {
				return fmt.Errorf("increase used quota for instant upload user %d: %w", userID, quotaUpdate.Error)
			}
			if quotaUpdate.RowsAffected == 0 {
				var exists int64
				_ = tx.Model(&model.User{}).Where("id = ?", userID).Count(&exists).Error
				if exists == 0 {
					return ErrUserNotFound
				}
				return ErrQuotaExceeded
			}

			// 4. 创建逻辑文件与初始版本记录
			logical = model.File{
				UserID:         userID,
				FolderID:       folderID,
				PhysicalFileID: physical.ID,
				Name:           name,
			}
			if err := tx.Create(&logical).Error; err != nil {
				if errors.Is(err, gorm.ErrDuplicatedKey) {
					return ErrFileAlreadyExists
				}
				return fmt.Errorf("create instant logical file: %w", err)
			}
			if err := tx.Create(&model.FileVersion{
				FileID:         logical.ID,
				PhysicalFileID: physical.ID,
				Source:         "upload",
				CreatedAt:      logical.CreatedAt,
			}).Error; err != nil {
				return fmt.Errorf("create instant initial version for file %d: %w", logical.ID, err)
			}
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	logical.PhysicalFile = physical
	return &logical, &physical, nil
}
