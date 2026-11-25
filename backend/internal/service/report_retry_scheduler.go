package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	reportRetrySchedulerLeaderLockKey = "reports:retry:leader"
	reportRetrySchedulerLockTTL       = 5 * time.Minute
	reportRetrySchedulerLockRenew     = 90 * time.Second
	reportRetrySchedulerTick          = 1 * time.Minute
	reportRetrySchedulerJobTimeout    = 5 * time.Minute
	// reportRetrySchedulerPushLease 推送任务租约，必须覆盖单条推送的最长耗时（5 分钟）。
	// 租约到期后任务才能被重新领取，因此宁长勿短。
	reportRetrySchedulerPushLease = 6 * time.Minute
	// reportRetrySchedulerPushClaim 每次领取条数。推送是顺序执行，逐条领取能让每条
	// 任务的租约从「即将执行」才开始计时，不会因为排队而提前过期。
	reportRetrySchedulerPushClaim = 1
	// reportRetrySchedulerRunBudget 单轮总预算：要覆盖生成任务（8 分钟）与推送重试。
	reportRetrySchedulerRunBudget = 12 * time.Minute
	// reportPushReconcileInterval 推送状态对账间隔：补齐「当前群全成功但 pushed_at 为空」。
	reportPushReconcileInterval = 10 * time.Minute
	// reportPushReconcileLimit 单次对账最多修复的报告数，避免长事务。
	reportPushReconcileLimit = 200
)

var reportRetrySchedulerReleaseScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0
`)

var reportRetrySchedulerRenewScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// ReportRetrySchedulerService 每 30 分钟重试生成/推送失败的报告任务。
//
// 与报告调度器一样受 REPORT_SCHEDULER_ENABLED 控制（dev 不跑），并用 Redis
// leader lock 保证多实例只有一个执行。任务失败后由报告服务把 next_retry_at
// 推到 30 分钟后；本服务每分钟扫一次到期任务。
type ReportRetrySchedulerService struct {
	reportService *ReportService
	retryRepo     ReportRetryRepository
	redisClient   *redis.Client
	cfg           *config.Config

	instanceID string
	startOnce  sync.Once
	stopOnce   sync.Once
	stopCtx    context.Context
	stop       context.CancelFunc
	wg         sync.WaitGroup

	// lastPushReconcile 只在 leader 的 run 协程里读写，无需加锁。
	lastPushReconcile time.Time
}

// NewReportRetrySchedulerService 构造重试调度器。
func NewReportRetrySchedulerService(
	reportService *ReportService,
	retryRepo ReportRetryRepository,
	redisClient *redis.Client,
	cfg *config.Config,
) *ReportRetrySchedulerService {
	return &ReportRetrySchedulerService{
		reportService: reportService,
		retryRepo:     retryRepo,
		redisClient:   redisClient,
		cfg:           cfg,
		instanceID:    uuid.NewString(),
	}
}

// Start 启动后台重试循环。
func (s *ReportRetrySchedulerService) Start() {
	if s == nil || s.reportService == nil || s.retryRepo == nil {
		return
	}
	if s.cfg != nil && !s.cfg.Report.SchedulerEnabled {
		return
	}
	s.startOnce.Do(func() {
		s.stopCtx, s.stop = context.WithCancel(context.Background())
		s.wg.Add(1)
		logger.LegacyPrintf("service.report", "[ReportRetry] scheduler started (tick=1m, retry_interval=30m)")
		go s.run()
	})
}

// Stop 停止后台重试循环。
func (s *ReportRetrySchedulerService) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.stop != nil {
			s.stop()
		}
	})
	s.wg.Wait()
}

func (s *ReportRetrySchedulerService) run() {
	defer s.wg.Done()

	ticker := time.NewTicker(reportRetrySchedulerTick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.runOnce()
		case <-s.stopCtx.Done():
			return
		}
	}
}

func (s *ReportRetrySchedulerService) runOnce() {
	if s == nil || s.reportService == nil || s.retryRepo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, reportRetrySchedulerRunBudget)
	defer cancel()

	cfg, err := s.reportService.GetReportConfig(ctx)
	if err != nil || cfg == nil || !cfg.Enabled {
		return
	}

	release, ok := s.tryAcquireLeaderLock(ctx)
	if !ok {
		return
	}
	if release != nil {
		defer release()
	}
	stopRenew := s.startLockRenewer()
	defer stopRenew()

	// 生成任务（首次尝试 + 失败重试统一走任务表）：带租约并发领取，
	// 单个任务失败/卡住不影响其他人；本轮预算用尽后剩余任务保持 pending。
	if result, genErr := s.reportService.RunGenerationTasks(ctx, reportTaskWorkerBudget, reportTaskConcurrency); genErr != nil {
		logger.LegacyPrintf("service.report", "[ReportRetry] run generation tasks: %v", genErr)
	} else if result.Processed > 0 {
		logger.LegacyPrintf("service.report",
			"[ReportRetry] generation tasks processed=%d generated=%d skipped=%d failed=%d manual=%d rescheduled=%d",
			result.Processed, result.Generated, result.Skipped, result.Failed, result.ManualRepair, result.Rescheduled)
	}
	s.drainPushTasks(ctx, cfg)
	s.reconcilePushStates(ctx)
}

// reconcilePushStates 定期对账：所有当前群都成功、但 pushed_at 仍为空的报告，
// 直接把 pushed_at 补上。用于清理历史崩溃遗留的数据，也兜住极端并发窗口。
func (s *ReportRetrySchedulerService) reconcilePushStates(ctx context.Context) {
	if s == nil || s.reportService == nil || s.reportService.groupRepo == nil {
		return
	}
	now := timezone.Now()
	if !s.lastPushReconcile.IsZero() && now.Sub(s.lastPushReconcile) < reportPushReconcileInterval {
		return
	}
	s.lastPushReconcile = now
	repaired, err := s.reportService.groupRepo.RepairPushStates(ctx, reportPushReconcileLimit)
	if err != nil {
		logger.LegacyPrintf("service.report", "[ReportReconcile] repair push states: %v", err)
		return
	}
	if repaired > 0 {
		logger.LegacyPrintf("service.report", "[ReportReconcile] repaired=%d push states", repaired)
	}
}

// drainPushTasks 逐条领取到期推送任务并执行，直到没有到期任务或本轮预算耗尽。
//
// 与生成任务一样走「claim → 执行 → 写结局」：任务行带 lease_owner/lease_until，
// 领取用 FOR UPDATE SKIP LOCKED，因此即使 leader 锁边界失效、出现两个扫描者，
// 同一行也不会被两边同时领走。
func (s *ReportRetrySchedulerService) drainPushTasks(ctx context.Context, cfg *ReportLLMConfig) {
	for {
		if ctx.Err() != nil {
			return
		}
		tasks, err := s.retryRepo.ClaimPush(ctx, s.reportService.newClaimID(), timezone.Now(),
			reportRetrySchedulerPushClaim, reportRetrySchedulerPushLease)
		if err != nil {
			logger.LegacyPrintf("service.report", "[ReportRetry] claim push tasks: %v", err)
			return
		}
		if len(tasks) == 0 {
			return
		}
		for _, task := range tasks {
			s.processPushTask(ctx, cfg, task)
		}
	}
}

func (s *ReportRetrySchedulerService) processPushTask(ctx context.Context, cfg *ReportLLMConfig, task ReportRetryTask) {
	// 写结局用独立 ctx：推送 ctx 被取消时也要把「重新排队」落库，避免任务卡到租约过期。
	finish := func(status, outcome, lastErr string, next *time.Time, consume bool) {
		if err := s.retryRepo.FinishPush(context.Background(), task.ID, task.LeaseOwner,
			status, outcome, truncateReportError(lastErr), next, consume); err != nil {
			if errors.Is(err, ErrReportTaskLeaseLost) {
				logger.LegacyPrintf("service.report",
					"[ReportRetry] push task=%d lease lost (owner=%s), result dropped", task.ID, task.LeaseOwner)
				return
			}
			logger.LegacyPrintf("service.report", "[ReportRetry] finish push task=%d status=%s: %v", task.ID, status, err)
		}
	}
	done := func() { finish(domain.ReportRetryStatusDone, "", "", nil, false) }

	if task.ReportID <= 0 || task.GroupID <= 0 {
		done()
		return
	}
	report, err := s.reportService.GetReport(ctx, task.ReportID)
	if err != nil || report == nil || report.Status != domain.ReportStatusDone {
		done()
		return
	}
	if report.PushedAt != nil {
		done()
		return
	}
	if cfg == nil || !cfg.FeishuEnabled {
		// 总开关关闭：暂停，等下次扫描；不标记 done，避免重新开启后丢失补发。
		next := nextReportRetryAt(timezone.Now())
		finish(domain.ReportRetryStatusPending, "", "feishu disabled", &next, false)
		return
	}
	if !reportTypePushEnabled(cfg, report.Type) {
		done()
		return
	}
	optIn, err := s.reportService.reportRepo.IsReportPushEnabled(ctx, report.UserID)
	if err != nil || !optIn {
		done()
		return
	}
	group, err := s.reportService.groupRepo.GetGroup(ctx, task.GroupID)
	if err != nil || group == nil || !group.Enabled {
		// 群已删除/停用：该群不再是推送目标，任务结束；
		// 同时重算一次状态，让「最后一个失败群被移除」后 pushed_at 能补上。
		done()
		s.reportService.refreshReportPushState(ctx, report)
		return
	}
	groups, err := s.reportService.groupRepo.ListEnabledGroupsForUser(ctx, report.UserID)
	if err != nil {
		// 查库失败不算任务失败：不消耗 attempts，稍后重排。
		next := nextReportRetryAt(timezone.Now())
		finish(domain.ReportRetryStatusPending, "", err.Error(), &next, false)
		return
	}
	found := false
	for _, g := range groups {
		if g.ID == group.ID {
			found = true
			break
		}
	}
	if !found {
		// 用户已被移出该群：任务结束，并按当前群重算状态。
		done()
		s.reportService.refreshReportPushState(ctx, report)
		return
	}
	// 同一 webhook 已经被成功投递过：只把该群标记成功，不重复发卡片。
	if s.webhookAlreadySucceeded(ctx, report.ID, *group) {
		_ = s.reportService.groupRepo.FinalizeDelivery(context.Background(), &ReportPushDelivery{
			ReportID:    report.ID,
			GroupID:     group.ID,
			GroupName:   group.Name,
			Status:      domain.ReportPushStatusSuccess,
			AttemptedAt: timezone.Now(),
		}, report.UserID, timezone.Now(), 0)
		done()
		s.reportService.refreshReportPushState(ctx, report)
		return
	}

	jobCtx, cancel := context.WithTimeout(ctx, reportRetrySchedulerJobTimeout)
	defer cancel()
	// autoRetry=false：失败后的排队/计数/上限统一由本调度器的 FinishPush 负责，
	// 避免 pushReportToGroup 内部 UpsertPush 与这里重复计数。
	if pushErr := s.reportService.pushReportToGroup(jobCtx, cfg, report, *group, false); pushErr == nil {
		logger.LegacyPrintf("service.report",
			"[ReportRetry] push retry done report=%d group=%d", report.ID, group.ID)
		done()
		return
	} else {
		logger.LegacyPrintf("service.report",
			"[ReportRetry] push retry failed report=%d group=%d err=%v", report.ID, group.ID, pushErr)
		status, outcome, next, consume := planPushFailure(task, pushErr, ctx.Err() != nil, timezone.Now())
		finish(status, outcome, pushErr.Error(), next, consume)
	}
}

// planPushFailure 决定一次推送失败后的任务去向：
//   - 本轮被取消（预算/停机）：不计次，1 分钟后重排，避免白占租约等 30 分钟；
//   - 永久错误（webhook 非法/404/未配置）：转 manual_repair，停止自动重试；
//   - 次数耗尽：转 failed，等人工介入；
//   - 其余（429/5xx/网络）：pending + 30min ± 5min 抖动，计入一次尝试。
func planPushFailure(task ReportRetryTask, pushErr error, canceled bool, now time.Time) (status, outcome string, next *time.Time, consume bool) {
	if canceled {
		t := now.Add(reportTaskRetryDelay)
		return domain.ReportRetryStatusPending, "", &t, false
	}
	permanent := reportFeishuErrorPermanent(pushErr) || errors.Is(pushErr, domain.ErrReportFeishuNotConfigured)
	if permanent {
		return domain.ReportRetryStatusManualRepair, domain.ReportTaskOutcomePermanent, nil, true
	}
	if task.Attempts+1 >= reportPushMaxAttempts {
		return domain.ReportRetryStatusFailed, domain.ReportTaskOutcomeAttempts, nil, true
	}
	t := nextReportRetryAt(now)
	return domain.ReportRetryStatusPending, "", &t, true
}

// webhookAlreadySucceeded 判断该群的 webhook 是否已被同一份报告成功投递过。
func (s *ReportRetrySchedulerService) webhookAlreadySucceeded(ctx context.Context, reportID int64, target ReportFeishuGroup) bool {
	url := strings.TrimSpace(target.WebhookURL)
	if url == "" {
		return false
	}
	deliveries, err := s.reportService.groupRepo.ListDeliveriesByReportIDs(ctx, []int64{reportID})
	if err != nil {
		return false
	}
	groups, err := s.reportService.groupRepo.ListGroups(ctx)
	if err != nil {
		return false
	}
	byID := make(map[int64]ReportFeishuGroup, len(groups))
	for _, g := range groups {
		byID[g.ID] = g
	}
	for _, d := range deliveries[reportID] {
		if d.Status != domain.ReportPushStatusSuccess {
			continue
		}
		if g, ok := byID[d.GroupID]; ok && strings.TrimSpace(g.WebhookURL) == url {
			return true
		}
	}
	return false
}

func reportTypePushEnabled(cfg *ReportLLMConfig, reportType string) bool {
	if cfg == nil {
		return false
	}
	switch reportType {
	case domain.ReportTypeDaily:
		return cfg.FeishuPushDaily
	case domain.ReportTypeWeekly:
		return cfg.FeishuPushWeekly
	case domain.ReportTypeMonthly:
		return cfg.FeishuPushMonthly
	default:
		return false
	}
}

// =========================
// Redis leader lock（与报告调度器同构，key 独立）
// =========================

func (s *ReportRetrySchedulerService) tryAcquireLeaderLock(ctx context.Context) (func(), bool) {
	if s == nil {
		return nil, false
	}
	if s.redisClient == nil {
		return nil, true
	}
	ok, err := s.redisClient.SetNX(ctx, reportRetrySchedulerLeaderLockKey, s.instanceID, reportRetrySchedulerLockTTL).Result()
	if err != nil || !ok {
		return nil, false
	}
	release := func() {
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = reportRetrySchedulerReleaseScript.Run(rctx, s.redisClient, []string{reportRetrySchedulerLeaderLockKey}, s.instanceID).Result()
	}
	return release, true
}

// startLockRenewer 持有锁期间续期，避免批量任务超过 5 分钟被第二实例抢占。
func (s *ReportRetrySchedulerService) startLockRenewer() func() {
	if s == nil || s.redisClient == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(reportRetrySchedulerLockRenew)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _ = reportRetrySchedulerRenewScript.Run(rctx, s.redisClient,
					[]string{reportRetrySchedulerLeaderLockKey}, s.instanceID,
					reportRetrySchedulerLockTTL.Milliseconds()).Result()
				cancel()
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}
