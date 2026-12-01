// admin_filters.go 对齐原 app/services/admin_filters.py:
// 后台列表、计数与批量操作共用的过滤谓词与计数口径。
//
// 一个 memory 可以关联多个文件，统计时先按 memory 聚合。
package repo

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"limedia/backend/internal/models"
)

// ---- 计数契约结构(json 字段名与序对齐 schemas/responses.py) ----

// MemoryCounts 对齐 responses.MemoryCounts。
type MemoryCounts struct {
	Photo int `json:"photo"`
	Video int `json:"video"`
}

// DisplayHealthCounts 对齐 responses.DisplayHealthCounts。
type DisplayHealthCounts struct {
	Displayable int `json:"displayable"`
	Excluded    int `json:"excluded"`
}

// BrowserCompatibilityCounts 对齐 responses.BrowserCompatibilityCounts。
type BrowserCompatibilityCounts struct {
	Supported   int `json:"supported"`
	Unsupported int `json:"unsupported"`
	Unknown     int `json:"unknown"`
}

// MemoryStatusCounts 对齐 responses.MemoryStatusCounts。
type MemoryStatusCounts struct {
	Published   int `json:"published"`
	Unpublished int `json:"unpublished"`
}

// AdminMemoryCounts 对齐 collect_counts 返回的字典结构。
type AdminMemoryCounts struct {
	Total         int                        `json:"total"`
	Counts        MemoryCounts               `json:"counts"`
	StatusCounts  MemoryStatusCounts         `json:"status_counts"`
	DisplayCounts DisplayHealthCounts        `json:"display_counts"`
	BrowserCounts BrowserCompatibilityCounts `json:"browser_counts"`
}

// AdminMemoryFilter 后台列表过滤参数,对齐 add_admin_filters 关键字。
type AdminMemoryFilter struct {
	Kind          *models.MemoryKind   // nil=不过滤
	Status        *models.MemoryStatus // nil=不过滤
	Keyword       string               // 空串=不过滤
	Display       string               // all|displayable|excluded(默认 all)
	Compatibility string               // all|supported|unsupported|unknown(默认 all)
}

// AdminBaseWhere 基础口径:memory join 文件且文件来自 baidupan
// (对齐 base_remote_statement 的 join + where,去重由计数/取数端处理)。
func AdminBaseWhere(b *sqlBuilder) string {
	return "f.source = " + b.placeholder("baidupan")
}

// AdminFilterWhere 追加后台过滤条件(kind/status/keyword/display/compatibility)。
// 条件作用于 (m, f) join 别名,与 Python 的 statement.where 链等价。
func AdminFilterWhere(b *sqlBuilder, filter AdminMemoryFilter) string {
	conds := []string{AdminBaseWhere(b)}

	if filter.Kind != nil {
		conds = append(conds, "m.kind = "+b.placeholder(*filter.Kind))
	}
	if filter.Status != nil {
		conds = append(conds, "m.status = "+b.placeholder(*filter.Status))
	}
	if filter.Keyword != "" {
		pattern := "%" + EscapeLike(filter.Keyword) + "%"
		p := b.placeholder(pattern)
		conds = append(conds,
			"(m.title ILIKE "+p+" ESCAPE '\\'"+
				" OR m.description ILIKE "+p+" ESCAPE '\\'"+
				" OR m.location ILIKE "+p+" ESCAPE '\\')")
	}
	switch filter.Display {
	case "displayable":
		conds = append(conds, b.displayableFilesCondition())
	case "excluded":
		conds = append(conds, "NOT "+b.displayableFilesCondition())
	}

	if filter.Compatibility != "" && filter.Compatibility != "all" {
		conds = append(conds,
			"(m.kind = "+b.placeholder(models.MemoryKindVideo)+
				" AND f.browser_compatibility = "+b.placeholder(models.BrowserCompatibilityState(filter.Compatibility))+")")
	}
	return strings.Join(conds, " AND ")
}

// CollectAdminCounts 一次聚合全部后台计数。兼容性按命中过滤的文件归类，
// 同一条视频优先归为支持，其次不支持，最后是未知。
func CollectAdminCounts(ctx context.Context, pool *pgxpool.Pool, filter AdminMemoryFilter) (*AdminMemoryCounts, error) {
	b := newAdminCond()
	where := AdminFilterWhere(b, filter)
	displayCondition := b.displayableFilesCondition()
	supportedState := b.placeholder(models.BrowserCompatibilityStateSupported)
	unsupportedState := b.placeholder(models.BrowserCompatibilityStateUnsupported)
	photoKind := b.placeholder(models.MemoryKindPhoto)
	videoKind := b.placeholder(models.MemoryKindVideo)
	publishedStatus := b.placeholder(models.MemoryStatusPublished)

	var total, photo, published, displayable, supported, unsupported, videoTotal int
	err := pool.QueryRow(ctx, `
		WITH matched AS (
			SELECT m.kind, m.status, bool_or(`+displayCondition+`) AS displayable,
			       bool_or(f.browser_compatibility = `+supportedState+`) AS has_supported,
			       bool_or(f.browser_compatibility = `+unsupportedState+`) AS has_unsupported
			FROM memories m
			JOIN memory_files f ON f.memory_id = m.id
			WHERE `+where+`
			GROUP BY m.id
		)
		SELECT count(*),
		       count(*) FILTER (WHERE kind = `+photoKind+`),
		       count(*) FILTER (WHERE status = `+publishedStatus+`),
		       count(*) FILTER (WHERE displayable),
		       count(*) FILTER (WHERE kind = `+videoKind+` AND has_supported),
		       count(*) FILTER (WHERE kind = `+videoKind+` AND NOT has_supported AND has_unsupported),
		       count(*) FILTER (WHERE kind = `+videoKind+`)
		FROM matched`, b.args...,
	).Scan(&total, &photo, &published, &displayable, &supported, &unsupported, &videoTotal)
	if err != nil {
		return nil, fmt.Errorf("后台计数查询失败: %w", err)
	}

	return &AdminMemoryCounts{
		Total: total,
		Counts: MemoryCounts{
			Photo: photo,
			Video: total - photo,
		},
		StatusCounts: MemoryStatusCounts{
			Published:   published,
			Unpublished: total - published,
		},
		DisplayCounts: DisplayHealthCounts{
			Displayable: displayable,
			Excluded:    total - displayable,
		},
		BrowserCounts: BrowserCompatibilityCounts{
			Supported:   supported,
			Unsupported: unsupported,
			Unknown:     videoTotal - supported - unsupported,
		},
	}, nil
}

// newAdminCond 计数/过滤谓词的构建器入口(包内直用 sqlBuilder)。
func newAdminCond() *sqlBuilder { return &sqlBuilder{version: ""} }

// AdminFilterWhereArgs 导出包装:返回过滤 WHERE 片段与参数(api 层组装用)。
func AdminFilterWhereArgs(filter AdminMemoryFilter) (string, []any) {
	b := newAdminCond()
	return AdminFilterWhere(b, filter), argsOf(b)
}

// CollectFilteredIDs 按过滤口径收集去重 memory id(批量任务候选,
// 对齐 admin.py batch-status 的 statement 全量取数)。
func CollectFilteredIDs(ctx context.Context, pool *pgxpool.Pool, filter AdminMemoryFilter) ([]uuid.UUID, error) {
	cond, args := AdminFilterWhereArgs(filter)
	rows, err := pool.Query(ctx,
		`SELECT DISTINCT m.id, m.created_at FROM memories m
		 JOIN memory_files f ON f.memory_id = m.id
		 WHERE `+cond+`
		 ORDER BY m.created_at DESC, m.id DESC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("批量候选查询失败: %w", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var createdAt time.Time
		if err := rows.Scan(&id, &createdAt); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
