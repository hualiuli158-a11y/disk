package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"disk/internal/cache"
	"disk/internal/model"
	"disk/internal/repository"
)

type downloadStateStub struct {
	deleted    bool
	physicalID uint64
	loads      int
}

func (r *downloadStateStub) FindDownloadState(_ context.Context, userID, fileID uint64) (*model.File, error) {
	if r.deleted {
		return nil, repository.ErrFileNotFound
	}
	return &model.File{ID: fileID, UserID: userID, PhysicalFileID: r.physicalID, FolderID: 2, Name: "doc"}, nil
}
func (r *downloadStateStub) FindDownloadPhysical(_ context.Context, id uint64) (*model.PhysicalFile, error) {
	r.loads++
	return &model.PhysicalFile{ID: id, StorageKey: "objects/test", Size: int64(id)}, nil
}
func (r *downloadStateStub) TrashFolder(context.Context, uint64, uint64, time.Time, time.Time) ([]uint64, error) {
	r.deleted = true
	return []uint64{10}, nil
}

func TestDeleteFolderCannotServeWarmOrRemoteStaleDownload(t *testing.T) {
	ctx := context.Background()
	r := &downloadStateStub{physicalID: 20}
	c := cache.NewFileMetadataCache(nil, nil)
	s := NewDownloadFileService(r, nil).WithCache(c)
	remote := NewDownloadFileService(r, nil).WithCache(cache.NewFileMetadataCache(nil, nil))
	for _, service := range []*DownloadFileService{s, remote} {
		if _, err := service.GetDownloadMeta(ctx, 1, 10); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewDeleteFolderService(r).WithCache(c).DeleteFolder(ctx, DeleteFolderInput{UserID: 1, FolderID: 2}); err != nil {
		t.Fatal(err)
	}
	for _, service := range []*DownloadFileService{s, remote} {
		if _, err := service.GetDownloadMeta(ctx, 1, 10); !errors.Is(err, ErrFileNotFound) {
			t.Fatalf("deleted download: %v", err)
		}
	}
	r.deleted = false
	if _, err := s.GetDownloadMeta(ctx, 1, 10); err != nil || r.loads != 3 {
		t.Fatalf("cache not invalidated: loads=%d err=%v", r.loads, err)
	}
	r.physicalID = 21
	if meta, err := remote.GetDownloadMeta(ctx, 1, 10); err != nil || meta.Size != 21 {
		t.Fatalf("stale content: %+v %v", meta, err)
	}
}
