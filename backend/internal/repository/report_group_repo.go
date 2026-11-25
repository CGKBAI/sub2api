package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// reportGroupRepository 报告飞书群组/成员/投递结果仓储。
// 群组与成员关系简单、查询以列表和批量为主，直接用原生 SQL，
// 避免为纯关联表引入 ent schema 与代码生成。
type reportGroupRepository struct {
	client *dbent.Client
}

// NewReportGroupRepository 构造报告飞书群组仓储。
func NewReportGroupRepository(client *dbent.Client) service.ReportGroupRepository {
	return &reportGroupRepository{client: client}
}

const reportFeishuGroupColumns = `
	g.id, g.name, g.webhook_url, g.secret, g.enabled,
	g.created_at, g.updated_at,
	(SELECT COUNT(*) FROM report_feishu_group_members m WHERE m.group_id = g.id) AS member_count
`

func scanReportFeishuGroup(row interface{ Scan(...any) error }) (*service.ReportFeishuGroup, error) {
	var g service.ReportFeishuGroup
	if err := row.Scan(
		&g.ID, &g.Name, &g.WebhookURL, &g.Secret, &g.Enabled,
		&g.CreatedAt, &g.UpdatedAt, &g.MemberCount,
	); err != nil {
		return nil, err
	}
	return &g, nil
}

func (r *reportGroupRepository) ListGroups(ctx context.Context) ([]service.ReportFeishuGroup, error) {
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT `+reportFeishuGroupColumns+`
		FROM report_feishu_groups g
		ORDER BY g.id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]service.ReportFeishuGroup, 0, 8)
	for rows.Next() {
		g, err := scanReportFeishuGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

func (r *reportGroupRepository) GetGroup(ctx context.Context, id int64) (*service.ReportFeishuGroup, error) {
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT `+reportFeishuGroupColumns+`
		FROM report_feishu_groups g
		WHERE g.id = $1
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, domain.ErrReportFeishuGroupNotFound
	}
	return scanReportFeishuGroup(rows)
}

func (r *reportGroupRepository) CreateGroup(ctx context.Context, g *service.ReportFeishuGroup) error {
	if g == nil {
		return errors.New("nil report feishu group")
	}
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		INSERT INTO report_feishu_groups (name, webhook_url, secret, enabled)
		VALUES ($1, $2, $3, $4)
		RETURNING id, created_at, updated_at
	`, g.Name, g.WebhookURL, g.Secret, g.Enabled)
	if isUniqueViolation(err) {
		return domain.ErrReportFeishuGroupNameDup
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return errors.New("insert report feishu group returned no row")
	}
	return rows.Scan(&g.ID, &g.CreatedAt, &g.UpdatedAt)
}

func (r *reportGroupRepository) UpdateGroup(ctx context.Context, g *service.ReportFeishuGroup) error {
	if g == nil {
		return errors.New("nil report feishu group")
	}
	client := clientFromContext(ctx, r.client)
	res, err := client.ExecContext(ctx, `
		UPDATE report_feishu_groups
		SET name = $2, webhook_url = $3, secret = $4, enabled = $5, updated_at = NOW()
		WHERE id = $1
	`, g.ID, g.Name, g.WebhookURL, g.Secret, g.Enabled)
	if isUniqueViolation(err) {
		return domain.ErrReportFeishuGroupNameDup
	}
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.ErrReportFeishuGroupNotFound
	}
	return nil
}

func (r *reportGroupRepository) DeleteGroup(ctx context.Context, id int64) error {
	client := clientFromContext(ctx, r.client)
	res, err := client.ExecContext(ctx, `DELETE FROM report_feishu_groups WHERE id = $1`, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.ErrReportFeishuGroupNotFound
	}
	return nil
}

func (r *reportGroupRepository) ListGroupMemberIDs(ctx context.Context, groupID int64) ([]int64, error) {
	if _, err := r.GetGroup(ctx, groupID); err != nil {
		return nil, err
	}
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT user_id
		FROM report_feishu_group_members
		WHERE group_id = $1
		ORDER BY user_id
	`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]int64, 0, 16)
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// ReplaceGroupMembers 在同一个事务里「清空 + 批量写入」成员，
// 避免删除成功但写入失败导致成员丢失。
// 注意不能用 `WITH deleted AS (DELETE ...) INSERT ...`：数据修改 CTE 与主语句
// 共享同一快照并发执行，INSERT 可能与尚未删除的旧成员冲突后被 DO NOTHING 吞掉。
func (r *reportGroupRepository) ReplaceGroupMembers(ctx context.Context, groupID int64, userIDs []int64) error {
	if _, err := r.GetGroup(ctx, groupID); err != nil {
		return err
	}
	client := clientFromContext(ctx, r.client)
	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Client().ExecContext(ctx, `
		DELETE FROM report_feishu_group_members WHERE group_id = $1
	`, groupID); err != nil {
		return err
	}
	if len(userIDs) > 0 {
		if _, err := tx.Client().ExecContext(ctx, `
			INSERT INTO report_feishu_group_members (group_id, user_id)
			SELECT $1, unnest($2::bigint[])
			ON CONFLICT (group_id, user_id) DO NOTHING
		`, groupID, pq.Array(userIDs)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *reportGroupRepository) ListEnabledGroupsForUser(ctx context.Context, userID int64) ([]service.ReportFeishuGroup, error) {
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT g.id, g.name, g.webhook_url, g.secret, g.enabled
		FROM report_feishu_groups g
		JOIN report_feishu_group_members m ON m.group_id = g.id
		WHERE m.user_id = $1 AND g.enabled = TRUE
		ORDER BY g.id
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]service.ReportFeishuGroup, 0, 4)
	for rows.Next() {
		var g service.ReportFeishuGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.WebhookURL, &g.Secret, &g.Enabled); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (r *reportGroupRepository) UpsertDelivery(ctx context.Context, d *service.ReportPushDelivery) error {
	if d == nil {
		return errors.New("nil report push delivery")
	}
	if d.AttemptedAt.IsZero() {
		d.AttemptedAt = time.Now()
	}
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		INSERT INTO report_feishu_deliveries
			(report_id, group_id, status, error, attempted_at, attempt_count)
		VALUES ($1, $2, $3, $4, $5, 1)
		ON CONFLICT (report_id, group_id) DO UPDATE SET
			status = EXCLUDED.status,
			error = EXCLUDED.error,
			attempted_at = EXCLUDED.attempted_at,
			attempt_count = report_feishu_deliveries.attempt_count + 1
		RETURNING attempt_count
	`, d.ReportID, d.GroupID, d.Status, d.Error, d.AttemptedAt)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return errors.New("upsert report delivery returned no row")
	}
	return rows.Scan(&d.AttemptCount)
}

func (r *reportGroupRepository) ListDeliveriesByReportIDs(ctx context.Context, reportIDs []int64) (map[int64][]service.ReportPushDelivery, error) {
	out := make(map[int64][]service.ReportPushDelivery, len(reportIDs))
	if len(reportIDs) == 0 {
		return out, nil
	}
	client := clientFromContext(ctx, r.client)
	rows, err := client.QueryContext(ctx, `
		SELECT d.report_id, d.group_id, COALESCE(g.name, ''), d.status, d.error,
		       d.attempted_at, d.attempt_count,
		       (g.id IS NOT NULL) AS group_exists,
		       COALESCE(g.enabled, FALSE) AS group_enabled,
		       (g.id IS NOT NULL AND g.enabled = TRUE AND EXISTS (
		           SELECT 1 FROM report_feishu_group_members m
		           WHERE m.group_id = d.group_id AND m.user_id = r.user_id
		       )) AS is_current
		FROM report_feishu_deliveries d
		JOIN reports r ON r.id = d.report_id
		LEFT JOIN report_feishu_groups g ON g.id = d.group_id
		WHERE d.report_id = ANY($1)
		ORDER BY d.report_id, d.group_id
	`, pq.Array(reportIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var d service.ReportPushDelivery
		if err := rows.Scan(
			&d.ReportID, &d.GroupID, &d.GroupName, &d.Status,
			&d.Error, &d.AttemptedAt, &d.AttemptCount,
			&d.GroupExists, &d.GroupEnabled, &d.IsCurrent,
		); err != nil {
			return nil, err
		}
		out[d.ReportID] = append(out[d.ReportID], d)
	}
	return out, rows.Err()
}

// FinalizeDelivery 在同一个事务里写入一条投递结果并重算报告推送状态。
//
// 为什么必须放在一个事务里：飞书 webhook 没有幂等键，重复发送无法完全避免，
// 但可以消灭「群已收到 + 投递已记录 + pushed_at 还没写」这个可重试窗口。
// 同时用 reports 行锁把同一份报告的并发投递串行化，确保最后一个成功的群
// 一定能看到其他群已提交的结果，不会出现两个事务互相看不见、谁都不写 pushed_at。
func (r *reportGroupRepository) FinalizeDelivery(ctx context.Context, d *service.ReportPushDelivery, userID int64, now time.Time, expectedGroups int) error {
	if d == nil {
		return errors.New("nil report push delivery")
	}
	if d.AttemptedAt.IsZero() {
		d.AttemptedAt = now
	}
	if now.IsZero() {
		now = time.Now()
	}
	client := clientFromContext(ctx, r.client)
	tx, err := client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	locked, err := tx.Client().QueryContext(ctx, `SELECT id FROM reports WHERE id = $1 FOR UPDATE`, d.ReportID)
	if err != nil {
		return err
	}
	if !locked.Next() {
		_ = locked.Close()
		if err := locked.Err(); err != nil {
			return err
		}
		return domain.ErrReportNotFound
	}
	_ = locked.Close()

	rows, err := tx.Client().QueryContext(ctx, `
		INSERT INTO report_feishu_deliveries
			(report_id, group_id, status, error, attempted_at, attempt_count)
		VALUES ($1, $2, $3, $4, $5, 1)
		ON CONFLICT (report_id, group_id) DO UPDATE SET
			status = EXCLUDED.status,
			error = EXCLUDED.error,
			attempted_at = EXCLUDED.attempted_at,
			attempt_count = report_feishu_deliveries.attempt_count + 1
		RETURNING attempt_count
	`, d.ReportID, d.GroupID, d.Status, d.Error, d.AttemptedAt)
	if err != nil {
		return err
	}
	if !rows.Next() {
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return errors.New("upsert report delivery returned no row")
	}
	if err := rows.Scan(&d.AttemptCount); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	total, failed, failures, err := currentDeliveryStateTx(ctx, tx.Client(), d.ReportID, userID)
	if err != nil {
		return err
	}
	// 一轮多群推送中，先成功的群不能立刻把报告标成已推送：
	// 必须等本轮所有目标群都落了投递记录（expectedGroups）。
	// expectedGroups=0 表示单群重试/对账：只按已存在的当前群记录判断，
	// 用户后来新加入的群不要求补发。
	complete := total > 0
	if expectedGroups > 0 {
		targets, err := currentTargetGroupCountTx(ctx, tx.Client(), userID)
		if err != nil {
			return err
		}
		threshold := expectedGroups
		if targets < threshold {
			threshold = targets
		}
		if total < threshold {
			complete = false
		}
	}
	switch {
	case complete && failed == 0:
		// 当前所有群都成功：写 pushed_at，并清空历史失败原因。
		if _, err := tx.Client().ExecContext(ctx, `
			UPDATE reports SET pushed_at = $2, last_push_error = '', updated_at = NOW() WHERE id = $1
		`, d.ReportID, now); err != nil {
			return err
		}
	case failed > 0:
		msg := truncatePushStateError(fmt.Sprintf("%s: %d/%d groups failed: %s",
			domain.ErrReportFeishuPushFailed.Error(), failed, total, strings.Join(failures, "；")))
		if _, err := tx.Client().ExecContext(ctx, `
			UPDATE reports SET last_push_error = $2, updated_at = NOW() WHERE id = $1
		`, d.ReportID, msg); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// currentDeliveryStateTx 只统计「当前推送目标」的投递结果：
// 群存在、群启用、且报告作者仍是群成员。已移除群/停用群的历史记录不参与判定。
func currentDeliveryStateTx(ctx context.Context, client *dbent.Client, reportID, userID int64) (total, failed int, failures []string, err error) {
	rows, err := client.QueryContext(ctx, `
		SELECT COALESCE(g.name, ''), d.status, d.error
		FROM report_feishu_deliveries d
		JOIN reports r ON r.id = d.report_id
		JOIN report_feishu_groups g ON g.id = d.group_id AND g.enabled = TRUE
		JOIN report_feishu_group_members m ON m.group_id = d.group_id AND m.user_id = $2
		WHERE d.report_id = $1 AND r.user_id = $2
		ORDER BY d.group_id
	`, reportID, userID)
	if err != nil {
		return 0, 0, nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var name, status, errMsg string
		if err := rows.Scan(&name, &status, &errMsg); err != nil {
			return 0, 0, nil, err
		}
		total++
		if status != domain.ReportPushStatusSuccess {
			failed++
			failures = append(failures, fmt.Sprintf("%s（%s）", name, errMsg))
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, err
	}
	return total, failed, failures, nil
}

// currentTargetGroupCountTx 返回用户当前所属的启用群数量（推送目标总数）。
func currentTargetGroupCountTx(ctx context.Context, client *dbent.Client, userID int64) (int, error) {
	rows, err := client.QueryContext(ctx, `
		SELECT COUNT(*)
		FROM report_feishu_groups g
		JOIN report_feishu_group_members m ON m.group_id = g.id
		WHERE m.user_id = $1 AND g.enabled = TRUE
	`, userID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, nil
	}
	var n int
	if err := rows.Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// RepairPushStates 对账：补齐「当前群全部成功、但 pushed_at 仍为空」的历史报告。
// 只扫最近 30 天，单次最多修 limit 条；返回实际修复数量。
func (r *reportGroupRepository) RepairPushStates(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	client := clientFromContext(ctx, r.client)
	res, err := client.ExecContext(ctx, `
		WITH target AS (
			SELECT d.report_id,
			       COUNT(*) AS total,
			       COUNT(*) FILTER (WHERE d.status <> 'success') AS failed
			FROM report_feishu_deliveries d
			JOIN reports r ON r.id = d.report_id
			JOIN report_feishu_groups g ON g.id = d.group_id AND g.enabled = TRUE
			JOIN report_feishu_group_members m ON m.group_id = d.group_id AND m.user_id = r.user_id
			WHERE r.pushed_at IS NULL
			  AND r.status = $2
			  AND r.created_at > NOW() - INTERVAL '30 days'
			  -- 避开正在进行的推送：刚更新过的报告留给事务路径自己收尾。
			  AND r.updated_at < NOW() - INTERVAL '1 minute'
			GROUP BY d.report_id
		), candidates AS (
			SELECT report_id FROM target
			WHERE total > 0 AND failed = 0
			LIMIT $1
		)
		UPDATE reports r
		SET pushed_at = NOW(), last_push_error = '', updated_at = NOW()
		FROM candidates c
		WHERE r.id = c.report_id
	`, limit, domain.ReportStatusDone)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

func truncatePushStateError(s string) string {
	if len(s) > 1000 {
		return s[:1000]
	}
	return s
}
