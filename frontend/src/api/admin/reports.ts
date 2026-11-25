/**
 * Admin Reports API endpoints (user daily/weekly reports)
 */

import { apiClient } from '../client'
import type { BasePaginationResponse } from '@/types'

/**
 * Generate-all runs one LLM call per active user sequentially on the backend,
 * so a full pass can easily take several minutes. The global 30s axios timeout
 * would abort the request mid-batch (surfacing as "Network error"), while the
 * backend keeps processing on a detached context. Align the client timeout with
 * the backend's 30-minute batch budget; single-user generation caps one LLM
 * call at 120s server-side, so allow 180s.
 */
const GENERATE_ALL_TIMEOUT_MS = 30 * 60 * 1000
const GENERATE_TIMEOUT_MS = 3 * 60 * 1000

export interface ReportStats {
  requests: number
  input_tokens: number
  output_tokens: number
  total_cost: number
  models: Record<string, number>
  model_tokens: Record<string, number>
  hourly: Record<string, number>
  prompt_count: number
}

export type ReportType = 'daily' | 'weekly' | 'monthly'

export interface Report {
  id: number
  user_id: number
  username: string
  type: ReportType
  period_start: string
  period_end: string
  stats: ReportStats
  ai_summary: string
  status: 'pending' | 'done' | 'failed'
  error?: string
  pushed_at?: string
  last_push_error?: string
  quality_warnings?: string
  push_deliveries?: ReportPushDelivery[]
  generation_retry_status?: 'pending' | 'manual_repair'
  generation_retry_at?: string
  generation_retry_error?: string
  created_at: string
  updated_at: string
}

export interface ReportPushDelivery {
  group_id: number
  group_name: string
  status: 'success' | 'failed'
  error?: string
  attempted_at: string
  attempt_count: number
  retry_status?: 'pending' | 'manual_repair'
  next_retry_at?: string
  /** false=历史投递（群已删除/停用或用户已不在群），不参与状态统计 */
  is_current?: boolean
}

export interface ReportFeishuGroup {
  id: number
  name: string
  webhook_url: string
  secret?: string
  enabled: boolean
  member_count: number
  user_ids?: number[]
  created_at: string
  updated_at: string
}

export interface ReportFeishuGroupPayload {
  name?: string
  webhook_url?: string
  secret?: string
  enabled?: boolean
  user_ids?: number[]
}

export interface ReportLLMConfig {
  enabled: boolean
  base_url: string
  api_key: string
  model: string
  max_prompts: number
  prompt_truncate_chars: number
  daily_schedule: string
  weekly_schedule: string
  monthly_schedule: string
  skip_holidays: boolean
  feishu_enabled: boolean
  feishu_webhook_url: string
  feishu_secret: string
  feishu_push_daily: boolean
  feishu_push_weekly: boolean
  feishu_push_monthly: boolean
}

export interface ReportTaskItem {
  user_id: number
  username: string
  status: 'pending' | 'manual_repair' | 'failed' | 'skipped' | 'done'
  outcome?: string
  attempts: number
  last_error?: string
  next_retry_at?: string
}

export interface ReportTaskSummary {
  type: ReportType
  period_start: string
  total: number
  done: number
  pending: number
  running: number
  skipped: number
  failed: number
  manual_repair: number
  items: ReportTaskItem[]
}

export interface ReportListFilters {
  type?: ReportType
  user_id?: number
  date?: string
}

export async function list(
  page: number = 1,
  pageSize: number = 50,
  filters?: ReportListFilters,
  options?: { signal?: AbortSignal }
): Promise<BasePaginationResponse<Report>> {
  const { data } = await apiClient.get<BasePaginationResponse<Report>>('/admin/reports', {
    params: { page, page_size: pageSize, ...filters },
    signal: options?.signal
  })
  return data
}

export async function getById(id: number): Promise<Report> {
  const { data } = await apiClient.get<Report>(`/admin/reports/${id}`)
  return data
}

export async function generate(request: {
  type: ReportType
  user_id: number
  date?: string
}): Promise<Report> {
  const { data } = await apiClient.post<Report>('/admin/reports/generate', request, {
    timeout: GENERATE_TIMEOUT_MS
  })
  return data
}

export interface GenerateAllResult {
  generated: number
  requested?: number
  error: string
  pending?: number
  skipped?: number
  failed?: number
  manual_repair?: number
  total?: number
}

export interface ReportActiveUser {
  user_id: number
  username: string
  email: string
  requests: number
}

export async function listActiveUsers(request: {
  type: ReportType
  date?: string
}): Promise<ReportActiveUser[]> {
  const { data } = await apiClient.get<ReportActiveUser[]>('/admin/reports/active-users', {
    params: request
  })
  return data
}

export async function generateAll(request: {
  type: ReportType
  date?: string
  user_ids?: number[]
}): Promise<GenerateAllResult> {
  const { data } = await apiClient.post<GenerateAllResult>('/admin/reports/generate-all', request, {
    timeout: GENERATE_ALL_TIMEOUT_MS
  })
  return data
}

export async function taskSummary(request: {
  type: ReportType
  date?: string
}): Promise<ReportTaskSummary> {
  const { data } = await apiClient.get<ReportTaskSummary>('/admin/reports/tasks/summary', {
    params: request
  })
  return data
}

export async function retryTasks(request: {
  type: ReportType
  date?: string
  statuses?: string[]
}): Promise<{ reset: number }> {
  const { data } = await apiClient.post<{ reset: number }>('/admin/reports/tasks/retry', request)
  return data
}

export async function getConfig(): Promise<ReportLLMConfig> {
  const { data } = await apiClient.get<ReportLLMConfig>('/admin/reports/config')
  return data
}

export async function updateConfig(
  request: Partial<Omit<ReportLLMConfig, 'api_key' | 'feishu_webhook_url' | 'feishu_secret'>> & {
    api_key?: string
    feishu_webhook_url?: string
    feishu_secret?: string
  }
): Promise<ReportLLMConfig> {
  const { data } = await apiClient.put<ReportLLMConfig>('/admin/reports/config', request)
  return data
}

export async function pushToFeishu(id: number): Promise<Report> {
  const { data } = await apiClient.post<Report>(`/admin/reports/${id}/push`)
  return data
}

// ===================== 报告群组 =====================

export async function listGroups(): Promise<ReportFeishuGroup[]> {
  const { data } = await apiClient.get<ReportFeishuGroup[]>('/admin/reports/groups')
  return data
}

export async function getGroup(id: number): Promise<ReportFeishuGroup> {
  const { data } = await apiClient.get<ReportFeishuGroup>(`/admin/reports/groups/${id}`)
  return data
}

export async function createGroup(payload: ReportFeishuGroupPayload): Promise<ReportFeishuGroup> {
  const { data } = await apiClient.post<ReportFeishuGroup>('/admin/reports/groups', payload)
  return data
}

export async function updateGroup(
  id: number,
  payload: ReportFeishuGroupPayload
): Promise<ReportFeishuGroup> {
  const { data } = await apiClient.put<ReportFeishuGroup>(`/admin/reports/groups/${id}`, payload)
  return data
}

export async function deleteGroup(id: number): Promise<void> {
  await apiClient.delete(`/admin/reports/groups/${id}`)
}

export async function setGroupMembers(id: number, userIds: number[]): Promise<void> {
  await apiClient.put(`/admin/reports/groups/${id}/members`, { user_ids: userIds })
}

export async function testGroup(id: number): Promise<void> {
  await apiClient.post(`/admin/reports/groups/${id}/test`)
}

const reportsAPI = {
  list,
  getById,
  generate,
  generateAll,
  listActiveUsers,
  taskSummary,
  retryTasks,
  getConfig,
  updateConfig,
  pushToFeishu,
  listGroups,
  getGroup,
  createGroup,
  updateGroup,
  deleteGroup,
  setGroupMembers,
  testGroup
}
export default reportsAPI
