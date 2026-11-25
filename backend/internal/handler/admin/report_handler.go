package admin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// ReportHandler handles admin daily/weekly report management
type ReportHandler struct {
	reportService *service.ReportService
}

// NewReportHandler creates a new admin report handler
func NewReportHandler(reportService *service.ReportService) *ReportHandler {
	return &ReportHandler{
		reportService: reportService,
	}
}

// List handles listing reports with filters
// GET /api/v1/admin/reports?type=daily&user_id=&date=YYYY-MM-DD
func (h *ReportHandler) List(c *gin.Context) {
	page, pageSize := response.ParsePagination(c)

	filters, ok := parseReportFilters(c)
	if !ok {
		return
	}

	params := pagination.PaginationParams{
		Page:     page,
		PageSize: pageSize,
	}

	items, paginationResult, err := h.reportService.ListReports(c.Request.Context(), params, filters)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	out := make([]dto.Report, 0, len(items))
	for i := range items {
		out = append(out, *dto.ReportFromService(&items[i]))
	}
	response.Paginated(c, out, paginationResult.Total, page, pageSize)
}

// GetByID handles getting a report by ID
// GET /api/v1/admin/reports/:id
func (h *ReportHandler) GetByID(c *gin.Context) {
	reportID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || reportID <= 0 {
		response.BadRequest(c, "Invalid report ID")
		return
	}

	item, err := h.reportService.GetReport(c.Request.Context(), reportID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, dto.ReportFromService(item))
}

// Push handles manually pushing a report to Feishu
// POST /api/v1/admin/reports/:id/push
func (h *ReportHandler) Push(c *gin.Context) {
	reportID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || reportID <= 0 {
		response.BadRequest(c, "Invalid report ID")
		return
	}

	item, err := h.reportService.PushReport(c.Request.Context(), reportID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportFromService(item))
}

type generateReportRequest struct {
	Type   string `json:"type" binding:"required,oneof=daily weekly monthly"`
	UserID int64  `json:"user_id" binding:"required,gt=0"`
	// Date 基准日期（YYYY-MM-DD，服务器时区）；为空取当天
	Date string `json:"date" binding:"omitempty,datetime=2006-01-02"`
}

type generateAllReportRequest struct {
	Type string `json:"type" binding:"required,oneof=daily weekly monthly"`
	// Date 基准日期（YYYY-MM-DD，服务器时区）；为空取当天
	Date string `json:"date" binding:"omitempty,datetime=2006-01-02"`
	// UserIDs 限定生成名单；为空表示本期所有活跃用户。
	UserIDs []int64 `json:"user_ids"`
}

// maxReportGenerateUsers 单次手动批量生成允许选择的最大用户数。
const maxReportGenerateUsers = 500

// Generate handles generating a report for one user (manual trigger / retry)
// POST /api/v1/admin/reports/generate
func (h *ReportHandler) Generate(c *gin.Context) {
	var req generateReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	ref, ok := reportRefDate(c, req.Date)
	if !ok {
		return
	}

	item, err := h.reportService.GenerateReport(c.Request.Context(), req.UserID, req.Type, ref, service.ReportTriggerManual, false)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportFromService(item))
}

// reportBatchGenerateTimeout caps a manual generate-all run. It mirrors the
// scheduler budget (report_scheduler.go) so a full sequential pass — one LLM
// call per active user — can finish even with many users.
const reportBatchGenerateTimeout = 30 * time.Minute

// GenerateAll handles generating reports for all active users (manual trigger)
// POST /api/v1/admin/reports/generate-all
func (h *ReportHandler) GenerateAll(c *gin.Context) {
	var req generateAllReportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	ref, ok := reportRefDate(c, req.Date)
	if !ok {
		return
	}

	// 显式传空数组视为参数错误：避免“想选 0 人”被误解成“全部活跃用户”。
	if req.UserIDs != nil && len(req.UserIDs) == 0 {
		response.BadRequest(c, "user_ids must not be empty; omit it to generate for all active users")
		return
	}
	userIDs := normalizeRequestUserIDs(req.UserIDs)
	if req.UserIDs != nil && len(userIDs) == 0 {
		response.BadRequest(c, "user_ids contains no valid user id")
		return
	}
	if len(userIDs) > maxReportGenerateUsers {
		response.BadRequest(c, fmt.Sprintf("too many users selected: max %d", maxReportGenerateUsers))
		return
	}
	if len(userIDs) > 0 {
		missing, err := h.reportService.MissingReportUserIDs(c.Request.Context(), userIDs)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		if len(missing) > 0 {
			response.BadRequest(c, "users not found: "+joinInt64s(missing))
			return
		}
	}

	// Detach from the request context: the batch runs one LLM call per user and
	// can outlive the HTTP request. If the client (or its 30s axios timeout)
	// disconnects, cancelling the request context would abort the remaining
	// users' reports. Run on a background context so the batch always completes.
	ctx, cancel := context.WithTimeout(context.Background(), reportBatchGenerateTimeout)
	defer cancel()

	generated, firstErr := h.reportService.GenerateForUsers(ctx, req.Type, ref, service.ReportTriggerManual, false, userIDs)
	if generated == 0 && firstErr != nil {
		response.ErrorFrom(c, firstErr)
		return
	}
	// 返回本轮的生成统计；pending>0 表示预算内没跑完，后台 worker 会继续（不会丢）。
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	summary, summaryErr := h.reportService.ReportTaskSummaryFor(sctx, req.Type, ref)
	scancel()
	resp := gin.H{
		"generated": generated,
		"requested": len(userIDs),
		"error":     errorString(firstErr),
	}
	if summaryErr == nil {
		resp["pending"] = summary.Pending + summary.Running
		resp["skipped"] = summary.Skipped
		resp["failed"] = summary.Failed
		resp["manual_repair"] = summary.ManualRepair
		resp["total"] = summary.Total
	}
	response.Success(c, resp)
}

// ActiveUsers 返回该周期内有用量的用户（管理端「选择用户生成」弹窗）。
// GET /api/v1/admin/reports/active-users?type=daily&date=YYYY-MM-DD
func (h *ReportHandler) ActiveUsers(c *gin.Context) {
	reportType := strings.TrimSpace(c.Query("type"))
	if reportType == "" {
		reportType = service.ReportTypeDaily
	}
	if reportType != service.ReportTypeDaily && reportType != service.ReportTypeWeekly && reportType != service.ReportTypeMonthly {
		response.BadRequest(c, "Invalid report type")
		return
	}
	ref, ok := reportRefDate(c, c.Query("date"))
	if !ok {
		return
	}
	users, err := h.reportService.ListActiveReportUsers(c.Request.Context(), reportType, ref)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportActiveUsersFromService(users))
}

// TaskSummary 返回某周期每个用户最新生成任务的状态分布与未完成名单。
// GET /api/v1/admin/reports/tasks/summary?type=daily&date=YYYY-MM-DD
func (h *ReportHandler) TaskSummary(c *gin.Context) {
	reportType := strings.TrimSpace(c.Query("type"))
	if reportType == "" {
		reportType = service.ReportTypeDaily
	}
	if reportType != service.ReportTypeDaily && reportType != service.ReportTypeWeekly && reportType != service.ReportTypeMonthly {
		response.BadRequest(c, "Invalid report type")
		return
	}
	ref, ok := reportRefDate(c, c.Query("date"))
	if !ok {
		return
	}
	summary, err := h.reportService.ReportTaskSummaryFor(c.Request.Context(), reportType, ref)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportTaskSummaryFromService(summary))
}

type retryReportTasksRequest struct {
	Type     string   `json:"type" binding:"required,oneof=daily weekly monthly"`
	Date     string   `json:"date" binding:"omitempty,datetime=2006-01-02"`
	Statuses []string `json:"statuses"`
}

// RetryTasks 把该周期未完成的任务重新置为 pending（管理端「补跑未完成」）。
// POST /api/v1/admin/reports/tasks/retry
func (h *ReportHandler) RetryTasks(c *gin.Context) {
	var req retryReportTasksRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	ref, ok := reportRefDate(c, req.Date)
	if !ok {
		return
	}
	reset, err := h.reportService.ResetReportTasks(c.Request.Context(), req.Type, ref, req.Statuses)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"reset": reset})
}

// GetConfig handles reading report LLM config
// GET /api/v1/admin/reports/config
func (h *ReportHandler) GetConfig(c *gin.Context) {
	cfg, err := h.reportService.GetReportConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, redactReportConfig(cfg))
}

type updateReportConfigRequest struct {
	Enabled             *bool   `json:"enabled"`
	BaseURL             *string `json:"base_url"`
	APIKey              *string `json:"api_key"`
	Model               *string `json:"model"`
	MaxPrompts          *int    `json:"max_prompts"`
	PromptTruncateChars *int    `json:"prompt_truncate_chars"`
	DailySchedule       *string `json:"daily_schedule"`
	WeeklySchedule      *string `json:"weekly_schedule"`
	MonthlySchedule     *string `json:"monthly_schedule"`
	SkipHolidays        *bool   `json:"skip_holidays"`
	FeishuEnabled       *bool   `json:"feishu_enabled"`
	// FeishuWebhookURL / FeishuSecret 为空时表示保留旧值（与 api_key 同语义）
	FeishuWebhookURL  *string `json:"feishu_webhook_url"`
	FeishuSecret      *string `json:"feishu_secret"`
	FeishuPushDaily   *bool   `json:"feishu_push_daily"`
	FeishuPushWeekly  *bool   `json:"feishu_push_weekly"`
	FeishuPushMonthly *bool   `json:"feishu_push_monthly"`
}

// UpdateConfig handles updating report LLM config
// PUT /api/v1/admin/reports/config
func (h *ReportHandler) UpdateConfig(c *gin.Context) {
	var req updateReportConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	cfg, err := h.reportService.GetReportConfig(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.BaseURL != nil {
		cfg.BaseURL = *req.BaseURL
	}
	if req.APIKey != nil && *req.APIKey != "" {
		cfg.APIKey = *req.APIKey
	}
	if req.Model != nil {
		cfg.Model = *req.Model
	}
	if req.MaxPrompts != nil {
		cfg.MaxPrompts = *req.MaxPrompts
	}
	if req.PromptTruncateChars != nil {
		cfg.PromptTruncateChars = *req.PromptTruncateChars
	}
	if req.DailySchedule != nil {
		cfg.DailySchedule = *req.DailySchedule
	}
	if req.WeeklySchedule != nil {
		cfg.WeeklySchedule = *req.WeeklySchedule
	}
	if req.MonthlySchedule != nil {
		cfg.MonthlySchedule = *req.MonthlySchedule
	}
	if req.SkipHolidays != nil {
		cfg.SkipHolidays = *req.SkipHolidays
	}
	if req.FeishuEnabled != nil {
		cfg.FeishuEnabled = *req.FeishuEnabled
	}
	if req.FeishuWebhookURL != nil && *req.FeishuWebhookURL != "" && *req.FeishuWebhookURL != dto.RedactedSecret {
		cfg.FeishuWebhookURL = *req.FeishuWebhookURL
	}
	if req.FeishuSecret != nil && *req.FeishuSecret != "" && *req.FeishuSecret != dto.RedactedSecret {
		cfg.FeishuSecret = *req.FeishuSecret
	}
	if req.FeishuPushDaily != nil {
		cfg.FeishuPushDaily = *req.FeishuPushDaily
	}
	if req.FeishuPushWeekly != nil {
		cfg.FeishuPushWeekly = *req.FeishuPushWeekly
	}
	if req.FeishuPushMonthly != nil {
		cfg.FeishuPushMonthly = *req.FeishuPushMonthly
	}

	updated, err := h.reportService.UpdateReportConfig(c.Request.Context(), cfg)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, redactReportConfig(updated))
}

// redactReportConfig 返回给前端时隐藏 API Key 与飞书 webhook/加签密钥。
func redactReportConfig(cfg *service.ReportLLMConfig) *service.ReportLLMConfig {
	if cfg == nil {
		return nil
	}
	out := *cfg
	if out.APIKey != "" {
		out.APIKey = "********"
	}
	if out.FeishuWebhookURL != "" {
		out.FeishuWebhookURL = "********"
	}
	if out.FeishuSecret != "" {
		out.FeishuSecret = "********"
	}
	return &out
}

func parseReportFilters(c *gin.Context) (service.ReportListFilters, bool) {
	filters := service.ReportListFilters{
		Type: strings.TrimSpace(c.Query("type")),
	}
	if filters.Type != "" && filters.Type != service.ReportTypeDaily && filters.Type != service.ReportTypeWeekly && filters.Type != service.ReportTypeMonthly {
		response.BadRequest(c, "type must be daily, weekly or monthly")
		return filters, false
	}

	if raw := strings.TrimSpace(c.Query("user_id")); raw != "" {
		uid, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || uid <= 0 {
			response.BadRequest(c, "Invalid user_id")
			return filters, false
		}
		filters.UserID = uid
	}

	if raw := strings.TrimSpace(c.Query("date")); raw != "" {
		day, err := timezone.ParseInLocation("2006-01-02", raw)
		if err != nil {
			response.BadRequest(c, "Invalid date, expect YYYY-MM-DD")
			return filters, false
		}
		filters.StartDate = day
		filters.EndDate = day.AddDate(0, 0, 1)
	}

	return filters, true
}

func reportRefDate(c *gin.Context, raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return timezone.Now(), true
	}
	ref, err := timezone.ParseInLocation("2006-01-02", raw)
	if err != nil {
		response.BadRequest(c, "Invalid date, expect YYYY-MM-DD")
		return time.Time{}, false
	}
	return ref, true
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func normalizeRequestUserIDs(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func joinInt64s(ids []int64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.FormatInt(id, 10))
	}
	return strings.Join(parts, ",")
}

// ===================== 报告群组管理 =====================

type reportFeishuGroupRequest struct {
	Name       string   `json:"name"`
	WebhookURL string   `json:"webhook_url"`
	Secret     string   `json:"secret"`
	Enabled    *bool    `json:"enabled"`
	UserIDs    *[]int64 `json:"user_ids"`
}

type reportFeishuGroupMembersRequest struct {
	UserIDs []int64 `json:"user_ids"`
}

// ListGroups 列出全部报告群组。
// GET /api/v1/admin/reports/groups
func (h *ReportHandler) ListGroups(c *gin.Context) {
	groups, err := h.reportService.ListFeishuGroups(c.Request.Context())
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	out := make([]dto.ReportFeishuGroup, 0, len(groups))
	for i := range groups {
		out = append(out, *dto.ReportFeishuGroupFromService(&groups[i], true, nil))
	}
	response.Success(c, out)
}

// GetGroup 获取群组详情（含成员 ID）。
// GET /api/v1/admin/reports/groups/:id
func (h *ReportHandler) GetGroup(c *gin.Context) {
	id, ok := parseReportGroupID(c)
	if !ok {
		return
	}
	group, members, err := h.reportService.GetFeishuGroup(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportFeishuGroupFromService(group, true, members))
}

// CreateGroup 新建报告群组。
// POST /api/v1/admin/reports/groups
func (h *ReportHandler) CreateGroup(c *gin.Context) {
	var req reportFeishuGroupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	group := &service.ReportFeishuGroup{
		Name:       req.Name,
		WebhookURL: req.WebhookURL,
		Secret:     req.Secret,
		Enabled:    enabled,
	}
	var userIDs []int64
	if req.UserIDs != nil {
		userIDs = *req.UserIDs
	}
	created, err := h.reportService.CreateFeishuGroup(c.Request.Context(), group, userIDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, dto.ReportFeishuGroupFromService(created, true, uniqueMemberIDs(userIDs)))
}

// UpdateGroup 更新报告群组；webhook/secret 留空或回传脱敏占位符时保留旧值。
// PUT /api/v1/admin/reports/groups/:id
func (h *ReportHandler) UpdateGroup(c *gin.Context) {
	id, ok := parseReportGroupID(c)
	if !ok {
		return
	}
	var req reportFeishuGroupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	existing, members, err := h.reportService.GetFeishuGroup(c.Request.Context(), id)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if strings.TrimSpace(req.Name) != "" {
		existing.Name = req.Name
	}
	if v := strings.TrimSpace(req.WebhookURL); v != "" && v != dto.RedactedSecret {
		existing.WebhookURL = v
	}
	if v := strings.TrimSpace(req.Secret); v != "" && v != dto.RedactedSecret {
		existing.Secret = v
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}

	updated, err := h.reportService.UpdateFeishuGroup(c.Request.Context(), existing, members, false)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if req.UserIDs != nil {
		if err := h.reportService.SetFeishuGroupMembers(c.Request.Context(), id, *req.UserIDs); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		members = uniqueMemberIDs(*req.UserIDs)
	}
	response.Success(c, dto.ReportFeishuGroupFromService(updated, true, members))
}

// DeleteGroup 删除报告群组。
// DELETE /api/v1/admin/reports/groups/:id
func (h *ReportHandler) DeleteGroup(c *gin.Context) {
	id, ok := parseReportGroupID(c)
	if !ok {
		return
	}
	if err := h.reportService.DeleteFeishuGroup(c.Request.Context(), id); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"deleted": true})
}

// SetGroupMembers 全量替换群组成员。
// PUT /api/v1/admin/reports/groups/:id/members
func (h *ReportHandler) SetGroupMembers(c *gin.Context) {
	id, ok := parseReportGroupID(c)
	if !ok {
		return
	}
	var req reportFeishuGroupMembersRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if err := h.reportService.SetFeishuGroupMembers(c.Request.Context(), id, req.UserIDs); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"user_ids": uniqueMemberIDs(req.UserIDs)})
}

// TestGroup 向群组发送测试卡片。
// POST /api/v1/admin/reports/groups/:id/test
func (h *ReportHandler) TestGroup(c *gin.Context) {
	id, ok := parseReportGroupID(c)
	if !ok {
		return
	}
	if err := h.reportService.TestFeishuGroup(c.Request.Context(), id); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"sent": true})
}

func parseReportGroupID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid report group ID")
		return 0, false
	}
	return id, true
}

func uniqueMemberIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
