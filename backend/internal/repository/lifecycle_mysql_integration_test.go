package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"disk/internal/model"
)

func TestRestoreProtectsAutosave(t *testing.T) {
	fx := newFilesTestFixture(t)
	ctx := context.Background()
	a, b := filesTestSHA(6101), filesTestSHA(6102)
	f, _, _ := mustUploadFilesTestFile(t, fx, "draft", a, 10)
	_, _, _, err := fx.repo.ReplaceFileContent(ctx, fx.userID, f.ID, a, b, 20, "objects/draft", false)
	if err != nil {
		t.Fatal(err)
	}
	before, err := fx.repo.ListFileVersions(ctx, fx.userID, f.ID)
	if err != nil || len(before) != 1 {
		t.Fatalf("before %v: %v", before, err)
	}
	if _, _, err := fx.repo.RestoreFileVersion(ctx, fx.userID, f.ID, before[0].ID, b); err != nil {
		t.Fatal(err)
	}
	after, err := fx.repo.ListFileVersions(ctx, fx.userID, f.ID)
	if err != nil || len(after) != 3 || after[1].PhysicalFile.SHA256 != b || after[0].Source != "restore" || filesTestUsedQuota(t, fx.tx, fx.userID) != 10 {
		t.Fatalf("lost autosave or quota: %v %v", after, err)
	}
}

func TestIndependentTrashAndInstantUploadAfterFolderDeletion(t *testing.T) {
	fx := newFilesTestFixture(t)
	ctx := context.Background()
	dirs := NewFoldersRepository(fx.tx)
	trash := NewTrashRepository(fx.tx)
	now := time.Now()
	child, err := dirs.CreateChildFolder(ctx, fx.userID, fx.folderID, "old")
	if err != nil {
		t.Fatal(err)
	}
	parent, err := dirs.CreateChildFolder(ctx, fx.userID, fx.folderID, "new")
	if err != nil {
		t.Fatal(err)
	}
	if err = dirs.MoveFolder(ctx, fx.userID, child.ID, parent.ID); err != nil {
		t.Fatal(err)
	}
	a := filesTestSHA(6201)
	f, _, _, err := fx.repo.CreateUploadedFile(ctx, fx.userID, child.ID, "doc", a, 10, "objects/kept")
	if err != nil {
		t.Fatal(err)
	}
	if err = trash.TrashFile(ctx, fx.userID, f.ID, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = fx.repo.CreateUploadedFile(ctx, fx.userID, child.ID, "other", a, 10, "objects/other")
	if err != nil {
		t.Fatal(err)
	}
	ids, err := trash.TrashFolder(ctx, fx.userID, parent.ID, now, now.Add(time.Hour))
	if err != nil || len(ids) != 1 || ids[0] == f.ID {
		t.Fatalf("deleted files %v %v", ids, err)
	}
	if _, _, err := fx.repo.CreateInstantFile(ctx, fx.userID, child.ID, "late", a); !errors.Is(err, ErrFileFolderNotFound) {
		t.Fatalf("late instant: %v", err)
	}
	entries, _, err := trash.ListTrash(ctx, fx.userID, 0, 10)
	if err != nil || len(entries) != 2 || entries[0].ResourceType != model.TrashResourceFolder {
		t.Fatalf("entries %v %v", entries, err)
	}
	keys, err := trash.PermanentlyDeleteTrash(ctx, fx.userID, entries[0].ID)
	if err != nil || len(keys) != 0 || filesTestUsedQuota(t, fx.tx, fx.userID) != 10 {
		t.Fatalf("parent purge %v %v", keys, err)
	}
	if destination, err := trash.RestoreTrash(ctx, fx.userID, entries[1].ID); err != nil || !destination.UsedRootFallback || !destination.IsRoot || destination.FolderID != fx.folderID {
		t.Fatalf("wrong destination: %+v, %v", destination, err)
	}
	file, err := fx.repo.FindDownloadState(ctx, fx.userID, f.ID)
	if err != nil || file.FolderID != fx.folderID {
		t.Fatalf("restore to root: %v %v", file, err)
	}
}

func TestLiteralSearchAndCleanupOwnership(t *testing.T) {
	fx := newFilesTestFixture(t)
	ctx := context.Background()
	for i, name := range []string{"a_b", "axb", "100%", "1000"} {
		mustUploadFilesTestFile(t, fx, name, filesTestSHA(6300+i), 10)
	}
	for _, q := range []string{"a_b", "100%"} {
		items, n, err := NewSearchRepository(fx.tx).Search(ctx, fx.userID, q, "all", 0, 10, "name", "asc", model.SearchFilters{})
		if err != nil || n != 1 || len(items) != 1 || items[0].Name != q {
			t.Fatalf("%s: %v %d %v", q, items, n, err)
		}
	}
	now := time.Now()
	foreign := model.OutboxEvent{EventID: "other", EventType: "DELETE_STORAGE_OBJECT", Payload: "{}", Status: "PENDING", NextRetryAt: now}
	if err := fx.tx.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	if err := WriteStorageCleanupEventTx(fx.tx, "objects/1", "test", now); err != nil {
		t.Fatal(err)
	}
	claims, err := NewOutboxRepository(fx.tx).ClaimPendingEvents(ctx, now.Add(time.Second), 100)
	if err != nil || len(claims) != 1 || claims[0].EventType != model.OutboxEventTypeStorageCleanup {
		t.Fatalf("claims: %v %v", claims, err)
	}
}

func TestSearchDirectoryAndDateFiltersUseSameCountAndRows(t *testing.T) {
	fx := newFilesTestFixture(t)
	ctx := context.Background()
	folders := NewFoldersRepository(fx.tx)
	scope, err := folders.CreateChildFolder(ctx, fx.userID, fx.folderID, "scope")
	if err != nil {
		t.Fatal(err)
	}
	child, err := folders.CreateChildFolder(ctx, fx.userID, scope.ID, "child")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 2, 0, 0, 0, 0, time.Local)
	before := from.AddDate(0, 0, 1)
	for i, item := range []struct {
		name   string
		folder uint64
		when   time.Time
	}{
		{"match-direct", scope.ID, from}, {"match-child", child.ID, from}, {"match-outside", fx.folderID, from},
		{"match-end", child.ID, before}, {"match-old", child.ID, from.Add(-time.Second)},
	} {
		file, _, _, err := fx.repo.CreateUploadedFile(ctx, fx.userID, item.folder, item.name, filesTestSHA(6620+i), 10, "objects/"+item.name)
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.tx.Model(file).UpdateColumn("updated_at", item.when).Error; err != nil {
			t.Fatal(err)
		}
	}
	search := NewSearchRepository(fx.tx)
	filters := model.SearchFilters{FolderID: scope.ID, ModifiedFrom: &from, ModifiedBefore: &before}
	for i, name := range []string{"match-child", "match-direct"} {
		rows, n, err := search.Search(ctx, fx.userID, "match", "all", i, 1, "name", "asc", filters)
		if err != nil || n != 2 || len(rows) != 1 || rows[0].Name != name {
			t.Fatalf("page %d: %v %d %v", i, rows, n, err)
		}
	}
	rows, n, err := search.Search(ctx, fx.userID+10000, "", "all", 0, 10, "name", "asc", filters)
	if err != nil || n != 0 || len(rows) != 0 {
		t.Fatalf("foreign directory: %v %d %v", rows, n, err)
	}
}
