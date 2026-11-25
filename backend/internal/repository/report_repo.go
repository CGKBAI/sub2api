package repository

import (
	"context"
	"sort"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/report"
	"github.com/Wei-Shaw/sub2api/ent/user"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

type reportRepository struct {
	client *dbent.Client
}

// NewReportRepository 构造报告仓储。
func NewReportRepository(client *dbent.Client) service.ReportRepository {
	return &reportRepository{client: client}
}

func (r *reportRepository) Create(ctx context.Context, rp *service.Report) error {
	client := clientFromContext(ctx, r.client)
	created, err := client.Report.Create().
		SetUserID(rp.UserID).
		SetType(rp.Type).
		SetPeriodStart(rp.PeriodStart).
		SetPeriodEnd(rp.PeriodEnd).
		SetStats(rp.Stats).
		SetAiSummary(rp.AISummary).
		SetStatus(rp.Status).
		SetError(rp.Error).
		SetQualityWarnings(rp.QualityWarnings).
		Save(ctx)
	if err != nil {
		return err
	}
	applyReportEntityToService(rp, created)
	return nil
}

func (r *reportRepository) Update(ctx context.Context, rp *service.Report) error {
	client := clientFromContext(ctx, r.client)
	updated, err := client.Report.UpdateOneID(rp.ID).
		SetUserID(rp.UserID).
		SetType(rp.Type).
		SetPeriodStart(rp.PeriodStart).
		SetPeriodEnd(rp.PeriodEnd).
		SetStats(rp.Stats).
		SetAiSummary(rp.AISummary).
		SetStatus(rp.Status).
		SetError(rp.Error).
		SetQualityWarnings(rp.QualityWarnings).
		Save(ctx)
	if err != nil {
		return translatePersistenceError(err, domain.ErrReportNotFound, nil)
	}
	applyReportEntityToService(rp, updated)
	return nil
}

func (r *reportRepository) GetByID(ctx context.Context, id int64) (*service.Report, error) {
	m, err := r.client.Report.Query().
		Where(report.IDEQ(id)).
		Only(ctx)
	if err != nil {
		return nil, translatePersistenceError(err, domain.ErrReportNotFound, nil)
	}
	out := reportEntityToService(m)
	r.attachUsernames(ctx, []*service.Report{out})
	return out, nil
}

func (r *reportRepository) GetByUserPeriod(ctx context.Context, userID int64, reportType string, periodStart time.Time) (*service.Report, error) {
	m, err := r.client.Report.Query().
		Where(
			report.UserIDEQ(userID),
			report.TypeEQ(reportType),
			report.PeriodStartEQ(periodStart),
		).
		Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return reportEntityToService(m), nil
}

func (r *reportRepository) List(
	ctx context.Context,
	params pagination.PaginationParams,
	filters service.ReportListFilters,
) ([]service.Report, *pagination.PaginationResult, error) {
	q := r.client.Report.Query()

	if filters.Type != "" {
		q = q.Where(report.TypeEQ(filters.Type))
	}
	if filters.UserID > 0 {
		q = q.Where(report.UserIDEQ(filters.UserID))
	}
	// 日期筛选用「周期覆盖」语义：period 与 [StartDate, EndDate) 有交集即命中。
	// 周报（period_start=周一）/月报（period_start=上月 1 日）在周中/月末查看时，
	// 按 period_start 落入所选日过滤会永远查不到；覆盖语义对日/周/月三种类型统一正确。
	if !filters.StartDate.IsZero() {
		q = q.Where(report.PeriodEndGT(filters.StartDate))
	}
	if !filters.EndDate.IsZero() {
		q = q.Where(report.PeriodStartLT(filters.EndDate))
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, nil, err
	}

	items, err := q.
		Order(dbent.Desc(report.FieldPeriodStart), dbent.Desc(report.FieldID)).
		Offset(params.Offset()).
		Limit(params.Limit()).
		All(ctx)
	if err != nil {
		return nil, nil, err
	}

	out := make([]service.Report, 0, len(items))
	ptrs := make([]*service.Report, 0, len(items))
	for _, m := range items {
		s := reportEntityToService(m)
		if s != nil {
			out = append(out, *s)
			ptrs = append(ptrs, &out[len(out)-1])
		}
	}
	r.attachUsernames(ctx, ptrs)
	return out, paginationResultFromTotal(int64(total), params), nil
}

// AggregateUserUsage 聚合 usage_logs：请求/token/费用/模型分布/活跃时段。
// 时区：小时分布按服务器配置时区（AT TIME ZONE $tz）计算。
func (r *reportRepository) AggregateUserUsage(ctx context.Context, userID int64, start, end time.Time) (domain.ReportStats, error) {
	stats := domain.ReportStats{
		Models:      map[string]int64{},
		ModelTokens: map[string]int64{},
		Hourly:      map[int]int64{},
	}
	client := clientFromContext(ctx, r.client)

	// 总量 + 模型分布（一次查询）
	rows, err := client.QueryContext(ctx, `
		SELECT
			COALESCE(model, '') AS model,
			COUNT(*) AS requests,
			COALESCE(SUM(input_tokens), 0) AS input_tokens,
			COALESCE(SUM(output_tokens), 0) AS output_tokens,
			COALESCE(SUM(total_cost), 0) AS total_cost
		FROM usage_logs
		WHERE user_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY COALESCE(model, '')
	`, userID, start, end)
	if err != nil {
		return stats, err
	}
	defer rows.Close()

	for rows.Next() {
		var model string
		var requests, inputTokens, outputTokens int64
		var totalCost float64
		if err := rows.Scan(&model, &requests, &inputTokens, &outputTokens, &totalCost); err != nil {
			return stats, err
		}
		stats.Requests += requests
		stats.InputTokens += inputTokens
		stats.OutputTokens += outputTokens
		stats.TotalCost += totalCost
		if model == "" {
			model = "unknown"
		}
		stats.Models[model] += requests
		stats.ModelTokens[model] += inputTokens + outputTokens
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}

	// 活跃时段（按服务器时区的小时直方图）
	tzName := reportTimezoneName()
	hourRows, err := client.QueryContext(ctx, `
		SELECT EXTRACT(hour FROM (created_at AT TIME ZONE $4))::int AS hour, COUNT(*) AS requests
		FROM usage_logs
		WHERE user_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY 1
	`, userID, start, end, tzName)
	if err != nil {
		// 小时分布失败不阻塞报告生成
		return stats, nil
	}
	defer hourRows.Close()
	for hourRows.Next() {
		var hour, requests int
		if err := hourRows.Scan(&hour, &requests); err == nil {
			stats.Hourly[hour] = int64(requests)
		}
	}
	_ = hourRows.Err()

	return stats, nil
}

// FetchUserTurns 拉取用户在时间窗内的逐次请求快照（最新 limit 条），按时间正序返回。
// 优先取写入时抽好的 user_text（已剥掉 <system-reminder> 注入块），历史行没有该列
// 时回退到 full_prompt 头部 2000 字，由上层用正则提取真实提问。
func (r *reportRepository) FetchUserTurns(ctx context.Context, userID int64, start, end time.Time, limit int) ([]service.UserPromptSnippet, error) {
	if limit <= 0 {
		limit = 300
	}
	client := clientFromContext(ctx, r.client)

	rows, err := client.QueryContext(ctx, `
		SELECT COALESCE(model, ''), created_at,
		       COALESCE(user_text, '') AS user_text,
		       left(COALESCE(NULLIF(full_prompt, ''), NULLIF(redacted_preview, ''), ''), 2000) AS content
		FROM prompt_audit_events
		WHERE user_id = $1 AND created_at >= $2 AND created_at < $3
		ORDER BY created_at DESC
		LIMIT $4
	`, userID, start, end, limit)
	if err != nil {
		// 审计表不存在（未开启审计）等情况：返回空，报告退化为纯统计
		return nil, nil
	}
	defer rows.Close()

	out := make([]service.UserPromptSnippet, 0, limit)
	for rows.Next() {
		var snip service.UserPromptSnippet
		var userText string
		if err := rows.Scan(&snip.Model, &snip.CreatedAt, &userText, &snip.Content); err != nil {
			return out, err
		}
		if userText = strings.TrimSpace(userText); userText != "" {
			snip.Content = userText
			snip.CleanText = true
		}
		out = append(out, snip)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	// 倒序读取，反转为时间正序
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// FetchPromptSnapshots 拉取时间窗内用于对话区窗口采样的会话快照，按时间正序。
// 选取策略（session 感知）：
//  1. session_id 非空的行按 session 分组，每个 session 取**两条**：
//     - latest：该 session 最后一次请求（"会话至今"的完整快照，尾部=最近的工作）；
//     - mid：会话时间中点之前最近的一条（其尾部恰好覆盖 latest 被 64k 截断丢掉的中段）。
//     同 session 的每条请求都是累积前缀快照，单取 latest 只能看到"现在"，中段永远
//     看不到；补一条 mid 等于用零成本把当天覆盖面翻倍。session 数超过 count 时取
//     最近 count 个——多 session 用户不会漏掉整个会话；
//  2. session_id 为空的行（迁移 234 前的历史数据/无会话头客户端）保留全天均匀分布兜底。
func (r *reportRepository) FetchPromptSnapshots(ctx context.Context, userID int64, start, end time.Time, count int) ([]service.UserPromptSnippet, error) {
	if count <= 0 {
		count = 8
	}
	client := clientFromContext(ctx, r.client)

	// ① 有 session_id：每 session 取 latest + mid 两条，最多 count 个最近 session。
	//    命中部分索引 idx_prompt_audit_events_session (user_id, session_id, created_at DESC)。
	sessionRows, err := client.QueryContext(ctx, `
		WITH bounds AS (
		    SELECT session_id, MIN(created_at) AS first_at, MAX(created_at) AS last_at
		    FROM prompt_audit_events
		    WHERE user_id = $1 AND created_at >= $2 AND created_at < $3 AND session_id <> ''
		    GROUP BY session_id
		    ORDER BY MAX(created_at) DESC
		    LIMIT $4
		),
		latest AS (
		    SELECT DISTINCT ON (e.session_id) e.id
		    FROM prompt_audit_events e
		    JOIN bounds b ON b.session_id = e.session_id
		    WHERE e.user_id = $1 AND e.created_at >= $2 AND e.created_at < $3
		    ORDER BY e.session_id, e.created_at DESC, e.id DESC
		),
		mid AS (
		    SELECT DISTINCT ON (e.session_id) e.id
		    FROM prompt_audit_events e
		    JOIN bounds b ON b.session_id = e.session_id
		    WHERE e.user_id = $1 AND e.created_at >= $2 AND e.created_at < $3
		      AND e.created_at < b.first_at + (b.last_at - b.first_at) / 2
		    ORDER BY e.session_id, e.created_at DESC, e.id DESC
		)
		SELECT COALESCE(e.model, '') AS model, e.created_at,
		       COALESCE(NULLIF(e.full_prompt, ''), '') AS content
		FROM prompt_audit_events e
		WHERE e.id IN (SELECT id FROM latest UNION SELECT id FROM mid)
		ORDER BY e.created_at
	`, userID, start, end, count)
	if err != nil {
		// 审计表不存在（未开启审计）等情况：返回空，报告退化为纯统计
		return nil, nil
	}
	defer sessionRows.Close()

	out := make([]service.UserPromptSnippet, 0, count*4)
	for sessionRows.Next() {
		var snip service.UserPromptSnippet
		if err := sessionRows.Scan(&snip.Model, &snip.CreatedAt, &snip.Content); err != nil {
			return out, err
		}
		out = append(out, snip)
	}
	if err := sessionRows.Err(); err != nil {
		return out, err
	}

	// ② 无 session_id：均匀分布兜底
	fallbackRows, err := client.QueryContext(ctx, `
		WITH windowed AS (
		    SELECT COALESCE(model, '') AS model, created_at,
		           COALESCE(NULLIF(full_prompt, ''), '') AS content,
		           ROW_NUMBER() OVER (ORDER BY id) AS rn,
		           COUNT(*) OVER () AS total
		    FROM prompt_audit_events
		    WHERE user_id = $1 AND created_at >= $2 AND created_at < $3 AND session_id = ''
		)
		SELECT model, created_at, content FROM windowed
		WHERE total <= $4
		   OR (rn - 1) % GREATEST(1, total / $4) = 0
		   OR rn = total
		ORDER BY created_at
	`, userID, start, end, count)
	if err != nil {
		return out, nil
	}
	defer fallbackRows.Close()

	for fallbackRows.Next() {
		var snip service.UserPromptSnippet
		if err := fallbackRows.Scan(&snip.Model, &snip.CreatedAt, &snip.Content); err != nil {
			return out, err
		}
		out = append(out, snip)
	}
	if err := fallbackRows.Err(); err != nil {
		return out, err
	}

	// 两路结果各路内部已按时间正序，此处按时间归并保证整体正序
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// ListActiveUserIDs 列出时间窗内有用量的用户。
func (r *reportRepository) ListActiveUserIDs(ctx context.Context, start, end time.Time) ([]int64, error) {
	client := clientFromContext(ctx, r.client)

	rows, err := client.QueryContext(ctx, `
		SELECT DISTINCT user_id FROM usage_logs
		WHERE created_at >= $1 AND created_at < $2
	`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]int64, 0, 16)
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return out, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// ListActiveUsers 列出时间窗内有用量的用户，供管理端「选择用户生成」。
// 按请求数倒序，方便管理员优先挑重度使用者。
func (r *reportRepository) ListActiveUsers(ctx context.Context, start, end time.Time) ([]service.ReportActiveUser, error) {
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT u.id, COALESCE(u.username, ''), COALESCE(u.email, ''), COUNT(*) AS requests
		FROM usage_logs l
		JOIN users u ON u.id = l.user_id
		WHERE l.created_at >= $1 AND l.created_at < $2
		GROUP BY u.id, u.username, u.email
		ORDER BY requests DESC, u.id
	`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]service.ReportActiveUser, 0, 32)
	for rows.Next() {
		var u service.ReportActiveUser
		if err := rows.Scan(&u.UserID, &u.Username, &u.Email, &u.Requests); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListExistingUserIDs 返回给定 ID 中真实存在的用户集合。
func (r *reportRepository) ListExistingUserIDs(ctx context.Context, ids []int64) (map[int64]struct{}, error) {
	out := make(map[int64]struct{}, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT id FROM users WHERE id = ANY($1)
	`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// ListGeneratedUserIDs 列出该周期已有成功报告（status=done）的用户，用于批量生成上账时跳过已完成的人。
func (r *reportRepository) ListGeneratedUserIDs(ctx context.Context, reportType string, periodStart time.Time) (map[int64]struct{}, error) {
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT user_id FROM reports
		WHERE type = $1 AND period_start = $2 AND status = 'done'
	`, reportType, periodStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[int64]struct{}, 16)
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out[uid] = struct{}{}
	}
	return out, rows.Err()
}

// GetUsername 查询用户显示名（users.username，报告标题用）。
// 用户不存在或已删除时返回空串（标题退化为不带姓名）。
func (r *reportRepository) GetUsername(ctx context.Context, userID int64) (string, error) {
	u, err := r.client.User.Query().
		Where(user.ID(userID)).
		Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return u.Username, nil
}

// IsReportPushEnabled 查询用户是否参与报告飞书自动推送。
// 用户不存在或已删除时返回 false。
func (r *reportRepository) IsReportPushEnabled(ctx context.Context, userID int64) (bool, error) {
	u, err := r.client.User.Query().
		Where(user.ID(userID)).
		Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return u.ReportPushEnabled, nil
}

// GetReportGoal 查询用户自行填写的日报近期目标（users.report_goal）。
// 用户不存在或已删除时返回空串（日报按无目标生成）。
func (r *reportRepository) GetReportGoal(ctx context.Context, userID int64) (string, error) {
	u, err := r.client.User.Query().
		Where(user.ID(userID)).
		Only(ctx)
	if err != nil {
		if dbent.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return u.ReportGoal, nil
}

// MarkPushResult 记录报告最近一次飞书推送结果。
// pushErr 为空 = 成功：写 pushed_at 并清空 last_push_error；否则仅记录失败原因。
func (r *reportRepository) MarkPushResult(ctx context.Context, id int64, pushedAt time.Time, pushErr string) error {
	client := clientFromContext(ctx, r.client)
	upd := client.Report.UpdateOneID(id).SetLastPushError(pushErr)
	if pushErr == "" {
		upd = upd.SetPushedAt(pushedAt)
	}
	if _, err := upd.Save(ctx); err != nil {
		return translatePersistenceError(err, domain.ErrReportNotFound, nil)
	}
	return nil
}

// attachUsernames 批量补齐 username（users 表 LEFT JOIN 等价实现）。
func (r *reportRepository) attachUsernames(ctx context.Context, items []*service.Report) {
	if len(items) == 0 {
		return
	}
	ids := make([]int64, 0, len(items))
	seen := map[int64]struct{}{}
	for _, it := range items {
		if it == nil || it.UserID <= 0 {
			continue
		}
		if _, ok := seen[it.UserID]; ok {
			continue
		}
		seen[it.UserID] = struct{}{}
		ids = append(ids, it.UserID)
	}
	if len(ids) == 0 {
		return
	}

	users, err := r.client.User.Query().
		Where(user.IDIn(ids...)).
		All(ctx)
	if err != nil {
		return
	}
	names := make(map[int64]string, len(users))
	for _, u := range users {
		names[u.ID] = u.Username
	}
	for _, it := range items {
		if it != nil {
			it.Username = names[it.UserID]
		}
	}
}

func applyReportEntityToService(dst *service.Report, src *dbent.Report) {
	if dst == nil || src == nil {
		return
	}
	dst.ID = src.ID
	dst.UserID = src.UserID
	dst.Type = src.Type
	dst.PeriodStart = src.PeriodStart
	dst.PeriodEnd = src.PeriodEnd
	dst.Stats = src.Stats
	dst.AISummary = src.AiSummary
	dst.Status = src.Status
	dst.Error = src.Error
	dst.PushedAt = src.PushedAt
	dst.LastPushError = src.LastPushError
	dst.QualityWarnings = src.QualityWarnings
	dst.CreatedAt = src.CreatedAt
	dst.UpdatedAt = src.UpdatedAt
}

func reportEntityToService(m *dbent.Report) *service.Report {
	if m == nil {
		return nil
	}
	return &service.Report{
		ID:              m.ID,
		UserID:          m.UserID,
		Type:            m.Type,
		PeriodStart:     m.PeriodStart,
		PeriodEnd:       m.PeriodEnd,
		Stats:           m.Stats,
		AISummary:       m.AiSummary,
		Status:          m.Status,
		Error:           m.Error,
		PushedAt:        m.PushedAt,
		LastPushError:   m.LastPushError,
		QualityWarnings: m.QualityWarnings,
		CreatedAt:       m.CreatedAt,
		UpdatedAt:       m.UpdatedAt,
	}
}

func reportTimezoneName() string {
	if name := timezone.Name(); name != "" && name != "Local" {
		return name
	}
	return "UTC"
}
