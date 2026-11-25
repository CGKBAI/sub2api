-- 推送状态对账索引：定期扫描「已完成但还没写 pushed_at」的报告。
-- 只覆盖需要的行（partial index），对现有数据纯增量、无锁表风险。
CREATE INDEX IF NOT EXISTS idx_reports_push_pending
    ON reports (created_at)
    WHERE pushed_at IS NULL AND status = 'done';

COMMENT ON INDEX idx_reports_push_pending IS '报告推送状态对账：pushed_at 为空且已完成的报告';
