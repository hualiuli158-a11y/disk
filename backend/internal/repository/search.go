package repository

import (
	"context"
	"fmt"
	"strings"
	"time"

	"disk/internal/model"

	"gorm.io/gorm"
)

type SearchRepository struct {
	db *gorm.DB
}

// NewSearchRepository 使用指定数据库连接创建搜索仓储。
func NewSearchRepository(db *gorm.DB) *SearchRepository {
	return &SearchRepository{db: db}
}

// Search 按名称关键字和资源类型分页搜索当前用户的文件夹与文件，并返回结果总数。
func (r *SearchRepository) Search(
	ctx context.Context,
	userID uint64,
	query string,
	kind string,
	offset int,
	limit int,
	sortField string,
	sortOrder string,
	filters model.SearchFilters,
) ([]model.ContentItem, int64, error) {
	sortColumns := map[string]string{
		"name":       "name",
		"size":       "size",
		"created_at": "created_at",
		"updated_at": "updated_at",
	}
	column, ok := sortColumns[sortField]
	if !ok {
		return nil, 0, fmt.Errorf("unsupported search sort field %q", sortField)
	}
	order := "ASC"
	if sortOrder == "desc" {
		order = "DESC"
	} else if sortOrder != "asc" {
		return nil, 0, fmt.Errorf("unsupported search sort order %q", sortOrder)
	}

	pattern := "%" + strings.NewReplacer("/", "//", "%", "/%", "_", "/_").Replace(query) + "%"
	folderQuery := `SELECT id, 'folder' AS kind, 0 AS kind_order, parent_id, name,
		CAST(NULL AS SIGNED) AS size, NULL AS sha256, created_at, updated_at
		FROM folders WHERE user_id = ? AND parent_id IS NOT NULL AND deleted_at IS NULL AND name LIKE ? ESCAPE '/'`
	fileQuery := `SELECT f.id, 'file' AS kind, 1 AS kind_order, f.folder_id AS parent_id, f.name,
		p.size AS size, p.sha256 AS sha256, f.created_at, f.updated_at
		FROM files AS f JOIN physical_files AS p ON p.id = f.physical_file_id
		WHERE f.user_id = ? AND f.deleted_at IS NULL AND f.name LIKE ? ESCAPE '/'`

	folderArgs, fileArgs := []any{userID, pattern}, []any{userID, pattern}
	prefix := ""
	var scopeArgs []any
	if filters.FolderID != 0 {
		prefix = `WITH RECURSIVE search_scope(id) AS (
   SELECT id FROM folders WHERE id = ? AND user_id = ? AND deleted_at IS NULL AND deletion_key = ''
   UNION DISTINCT
   SELECT f.id FROM folders f JOIN search_scope s ON f.parent_id = s.id
   WHERE f.user_id = ? AND f.deleted_at IS NULL AND f.deletion_key = ''
  ) `
		scopeArgs = []any{filters.FolderID, userID, userID}
		folderQuery += " AND parent_id IN (SELECT id FROM search_scope)"
		fileQuery += " AND f.folder_id IN (SELECT id FROM search_scope)"
	}
	if filters.ModifiedFrom != nil {
		folderQuery += " AND updated_at >= ?"
		fileQuery += " AND f.updated_at >= ?"
		folderArgs = append(folderArgs, filters.ModifiedFrom.In(time.Local))
		fileArgs = append(fileArgs, filters.ModifiedFrom.In(time.Local))
	}
	if filters.ModifiedBefore != nil {
		folderQuery += " AND updated_at < ?"
		fileQuery += " AND f.updated_at < ?"
		folderArgs = append(folderArgs, filters.ModifiedBefore.In(time.Local))
		fileArgs = append(fileArgs, filters.ModifiedBefore.In(time.Local))
	}

	var baseQuery string
	args := append([]any{}, scopeArgs...)
	switch kind {
	case "folder":
		baseQuery, args = folderQuery, append(args, folderArgs...)
	case "file":
		baseQuery, args = fileQuery, append(args, fileArgs...)
	case "all":
		baseQuery = folderQuery + " UNION ALL " + fileQuery
		args = append(append(args, folderArgs...), fileArgs...)
	default:
		return nil, 0, fmt.Errorf("unsupported search kind %q", kind)
	}

	var total int64
	if err := r.db.WithContext(ctx).
		Raw(prefix+"SELECT COUNT(*) FROM ("+baseQuery+") AS results", args...).
		Scan(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count search results: %w", err)
	}

	items := make([]model.ContentItem, 0)
	listSQL := prefix + "SELECT id, kind, parent_id, name, size, sha256, created_at, updated_at FROM (" + baseQuery +
		") AS results ORDER BY kind_order ASC, " + column + " " + order + ", name ASC, id ASC LIMIT ? OFFSET ?"
	listArgs := append(append([]any{}, args...), limit, offset)
	if err := r.db.WithContext(ctx).Raw(listSQL, listArgs...).Scan(&items).Error; err != nil {
		return nil, 0, fmt.Errorf("search files and folders: %w", err)
	}
	return items, total, nil
}
