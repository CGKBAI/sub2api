<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { marked } from 'marked'
import DOMPurify from 'dompurify'
import userReportsAPI, { type Report, type ReportType } from '@/api/reports'
import { getProfile, updateProfile } from '@/api/user'
import { useAppStore } from '@/stores/app'
import AppLayout from '@/components/layout/AppLayout.vue'
import { EmptyState, LoadingSpinner } from '@/components/common'

marked.setOptions({ breaks: true, gfm: true })

const { t } = useI18n()
const appStore = useAppStore()

const activeTab = ref<ReportType>('daily')
const dailyDate = ref(todayStr())
const loading = ref(false)
const reports = ref<Report[]>([])

// 周报按周选（近 12 周，value=周一日期）；月报按月选（value=该月 1 日）
const weekOptions = (() => {
  const pad = (n: number) => String(n).padStart(2, '0')
  const fmt = (d: Date) => `${pad(d.getMonth() + 1)}.${pad(d.getDate())}`
  const day = new Date().getDay()
  const monday = new Date()
  monday.setDate(monday.getDate() - (day === 0 ? 6 : day - 1))
  const out: { value: string; label: string }[] = []
  for (let i = 0; i < 12; i++) {
    const start = new Date(monday)
    start.setDate(monday.getDate() - 7 * i)
    const end = new Date(start)
    end.setDate(start.getDate() + 6)
    out.push({
      value: `${start.getFullYear()}-${pad(start.getMonth() + 1)}-${pad(start.getDate())}`,
      label: `${fmt(start)} ~ ${fmt(end)}`
    })
  }
  return out
})()
const weeklyDate = ref(weekOptions[0]?.value ?? todayStr())
const monthlyDate = ref(todayStr().slice(0, 7))
const activeDate = computed(() => {
  if (activeTab.value === 'weekly') return weeklyDate.value
  if (activeTab.value === 'monthly') return monthlyDate.value ? `${monthlyDate.value}-01` : ''
  return dailyDate.value
})

// 飞书推送（默认不参与，v3.4：管理员可在用户管理打开，用户可自行双向切换）
const reportPushEnabled = ref(false)
const savingPushToggle = ref(false)
const pushingReportId = ref<number | null>(null)

// 近期目标（仅日报生成时读取；保存走 updateProfile.report_goal）
const goalText = ref('')
const savedGoalText = ref('')
const savingGoal = ref(false)

async function loadProfile() {
  try {
    const profile = await getProfile()
    reportPushEnabled.value = profile.report_push_enabled ?? false
    goalText.value = profile.report_goal ?? ''
    savedGoalText.value = goalText.value
  } catch {
    // profile 读取失败不阻塞报告页，开关保持默认不参与
  }
}

async function saveGoal() {
  const previous = savedGoalText.value
  savingGoal.value = true
  try {
    await updateProfile({ report_goal: goalText.value })
    savedGoalText.value = goalText.value
    appStore.showSuccess(t('admin.reports.goal.saved'))
  } catch (error: any) {
    goalText.value = previous
    appStore.showError(error?.message || String(error))
  } finally {
    savingGoal.value = false
  }
}

async function togglePush(enabled: boolean) {
  const previous = reportPushEnabled.value
  reportPushEnabled.value = enabled
  savingPushToggle.value = true
  try {
    await updateProfile({ report_push_enabled: enabled })
  } catch (error: any) {
    reportPushEnabled.value = previous
    appStore.showError(error?.message || String(error))
  } finally {
    savingPushToggle.value = false
  }
}

async function pushToFeishu(report: Report) {
  pushingReportId.value = report.id
  try {
    const updated = await userReportsAPI.pushMyReportToFeishu(report.id)
    const deliveries = (updated.push_deliveries ?? []).filter((d) => d.is_current !== false)
    const ok = deliveries.filter((d) => d.status === 'success').length
    if (deliveries.length > 0) {
      appStore.showSuccess(t('admin.reports.push.pushSuccessCount', { ok, total: deliveries.length }))
    } else {
      appStore.showSuccess(t('admin.reports.actions.pushSuccess'))
    }
    await load()
  } catch (error: any) {
    appStore.showError(error?.message || String(error))
  } finally {
    pushingReportId.value = null
  }
}

function pushDeliverySummary(report: Report) {
  const deliveries = (report.push_deliveries ?? []).filter((d) => d.is_current !== false)
  if (deliveries.length === 0) return null
  const ok = deliveries.filter((d) => d.status === 'success').length
  const failed = deliveries.filter((d) => d.status === 'failed')
  return {
    total: deliveries.length,
    ok,
    failed: failed.length,
    detail: failed
      .map((d) => {
        const retry =
          d.retry_status === 'manual_repair'
            ? ` · ${t('admin.reports.retry.pushManual')}`
            : d.retry_status === 'pending'
              ? ` · ${t('admin.reports.retry.pushRetrying')}`
              : ''
        return `${d.group_name || `#${d.group_id}`}: ${d.error || 'failed'}${retry}`
      })
      .join('\n')
  }
}

function todayStr(): string {
  const d = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
}

async function load() {
  loading.value = true
  try {
    const res = await userReportsAPI.listMyReports(1, 50, {
      type: activeTab.value,
      date: activeDate.value || undefined
    })
    reports.value = res.items ?? []
  } catch (error: any) {
    if (error?.code === 'ERR_CANCELED' || error?.name === 'AbortError') return
    appStore.showError(error?.message || t('admin.reports.empty'))
  } finally {
    loading.value = false
  }
}

watch([activeTab, dailyDate, weeklyDate, monthlyDate], load)
onMounted(() => {
  load()
  loadProfile()
})

function renderMarkdown(content: string): string {
  if (!content) return ''
  return DOMPurify.sanitize(marked.parse(content) as string)
}

function periodLabel(report: Report): string {
  const start = new Date(report.period_start)
  const end = new Date(report.period_end)
  const fmt = (d: Date) =>
    `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
  if (report.type === 'daily') {
    // 新报告 period_end = 当天切点；旧报告 period_end = 次日 00:00，只显示日期。
    if (fmt(start) !== fmt(end)) return fmt(start)
    const cutoff = `${String(end.getHours()).padStart(2, '0')}:${String(end.getMinutes()).padStart(2, '0')}`
    return `${fmt(start)}（截至 ${cutoff}）`
  }
  return `${fmt(start)} ~ ${fmt(end)}`
}

function statusBadgeClass(status: string): string {
  switch (status) {
    case 'done':
      return 'badge-success'
    case 'failed':
      return 'badge-danger'
    default:
      return 'badge-warning'
  }
}

const modelEntries = (report: Report) =>
  Object.entries(report.stats?.models ?? {})
    .sort((a, b) => b[1] - a[1])
    .slice(0, 6)
</script>

<template>
  <AppLayout>
    <div class="space-y-6">
      <div>
        <h1 class="text-2xl font-bold text-gray-900 dark:text-white">
          {{ t('admin.reports.title') }}
        </h1>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
          {{ t('admin.reports.description') }}
        </p>
        <label class="mt-2 flex w-fit items-center gap-2 text-sm text-gray-700 dark:text-gray-200" :title="t('admin.reports.actions.autoPushHint')">
          <input
            v-model="reportPushEnabled"
            type="checkbox"
            class="checkbox"
            :disabled="savingPushToggle"
            @change="togglePush(reportPushEnabled)"
          />
          {{ t('admin.reports.actions.autoPush') }}
        </label>
      </div>

      <!-- 近期目标：日报生成时读取，计划小节围绕目标拆解 -->
      <div class="card p-5">
        <div class="text-sm font-semibold text-gray-900 dark:text-white">
          {{ t('admin.reports.goal.title') }}
        </div>
        <textarea
          v-model="goalText"
          rows="3"
          maxlength="2000"
          class="input mt-2 w-full text-sm"
          :placeholder="t('admin.reports.goal.placeholder')"
        />
        <div class="mt-2 flex items-center justify-between gap-3">
          <span class="text-xs text-gray-400">{{ t('admin.reports.goal.hint') }}</span>
          <button
            class="btn btn-primary shrink-0 px-3 py-1.5 text-xs"
            :disabled="savingGoal || goalText.trim() === savedGoalText.trim()"
            @click="saveGoal"
          >
            {{ savingGoal ? t('admin.reports.goal.saving') : t('admin.reports.goal.save') }}
          </button>
        </div>
      </div>

      <!-- Tab + 日期 -->
      <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div class="flex rounded-lg border border-gray-200 dark:border-gray-700 p-0.5">
          <button
            v-for="tp in ['daily', 'weekly', 'monthly'] as const"
            :key="tp"
            class="rounded-md px-4 py-1.5 text-sm font-medium transition-colors"
            :class="
              activeTab === tp
                ? 'bg-indigo-600 text-white'
                : 'text-gray-600 dark:text-gray-300 hover:bg-gray-100 dark:hover:bg-gray-700'
            "
            @click="activeTab = tp"
          >
            {{ t(`admin.reports.tabs.${tp}`) }}
          </button>
        </div>
        <div class="flex items-center gap-2">
          <label class="text-sm text-gray-500 dark:text-gray-400">
            {{
              activeTab === 'weekly'
                ? t('admin.reports.filters.week')
                : activeTab === 'monthly'
                  ? t('admin.reports.filters.month')
                  : t('admin.reports.filters.date')
            }}
          </label>
          <input v-if="activeTab === 'daily'" v-model="dailyDate" type="date" class="input text-sm" />
          <select v-else-if="activeTab === 'weekly'" v-model="weeklyDate" class="input text-sm">
            <option v-for="w in weekOptions" :key="w.value" :value="w.value">{{ w.label }}</option>
          </select>
          <input v-else v-model="monthlyDate" type="month" class="input text-sm" />
          <button class="btn btn-secondary text-sm" :disabled="loading" @click="load">
            {{ t('admin.reports.filters.refresh') }}
          </button>
        </div>
      </div>

      <LoadingSpinner v-if="loading" />
      <EmptyState v-else-if="reports.length === 0" :description="t('admin.reports.empty')" />
      <div v-else class="grid grid-cols-1 gap-4">
        <div
          v-for="report in reports"
          :key="report.id"
          class="card p-5"
        >
          <div class="flex items-center gap-2">
            <span class="font-semibold text-gray-900 dark:text-white">
              {{ t(`admin.reports.tabs.${report.type}`) }}
            </span>
            <span class="badge" :class="statusBadgeClass(report.status)">
              {{ t(`admin.reports.status.${report.status}`) }}
            </span>
            <span
              v-if="pushDeliverySummary(report)"
              class="badge"
              :class="pushDeliverySummary(report)?.failed === 0 ? 'badge-success' : 'badge-danger'"
              :title="pushDeliverySummary(report)?.detail || ''"
            >
              {{
                pushDeliverySummary(report)?.failed === 0
                  ? t('admin.reports.push.pushSuccessCount', {
                      ok: pushDeliverySummary(report)?.ok,
                      total: pushDeliverySummary(report)?.total
                    })
                  : t('admin.reports.push.pushPartial', {
                      ok: pushDeliverySummary(report)?.ok,
                      total: pushDeliverySummary(report)?.total
                    })
              }}
            </span>
            <span
              v-else-if="report.pushed_at"
              class="badge badge-success"
              :title="new Date(report.pushed_at).toLocaleString()"
            >
              {{ t('admin.reports.push.pushed') }}
            </span>
            <span
              v-else-if="report.last_push_error"
              class="badge badge-danger"
              :title="report.last_push_error"
            >
              {{ t('admin.reports.push.pushFailed') }}
            </span>
            <span
              v-if="report.quality_warnings"
              class="badge badge-warning"
              :title="report.quality_warnings"
            >
              {{ t('admin.reports.push.qualityWarn') }}
            </span>
            <span
              v-if="report.generation_retry_status"
              class="badge"
              :class="report.generation_retry_status === 'manual_repair' ? 'badge-danger' : 'badge-warning'"
              :title="report.generation_retry_error || ''"
            >
              {{
                report.generation_retry_status === 'manual_repair'
                  ? t('admin.reports.retry.generationManual')
                  : t('admin.reports.retry.generationRetrying')
              }}
            </span>
            <span class="ml-auto text-xs text-gray-500 dark:text-gray-400">
              {{ periodLabel(report) }}
            </span>
            <button
              class="btn btn-secondary shrink-0 px-3 py-1 text-xs"
              :disabled="pushingReportId === report.id"
              @click="pushToFeishu(report)"
            >
              {{ pushingReportId === report.id ? t('admin.reports.actions.pushing') : t('admin.reports.actions.push') }}
            </button>
          </div>

          <div class="mt-3 grid grid-cols-2 gap-2 text-sm sm:grid-cols-4">
            <div>
              <div class="text-xs text-gray-400">{{ t('admin.reports.stats.requests') }}</div>
              <div class="font-medium text-gray-900 dark:text-white">{{ report.stats?.requests ?? 0 }}</div>
            </div>
            <div>
              <div class="text-xs text-gray-400">{{ t('admin.reports.stats.outputTokens') }}</div>
              <div class="font-medium text-gray-900 dark:text-white">
                {{ (report.stats?.output_tokens ?? 0).toLocaleString() }}
              </div>
            </div>
            <div>
              <div class="text-xs text-gray-400">{{ t('admin.reports.stats.inputTokens') }}</div>
              <div class="font-medium text-gray-900 dark:text-white">
                {{ (report.stats?.input_tokens ?? 0).toLocaleString() }}
              </div>
            </div>
            <div>
              <div class="text-xs text-gray-400">{{ t('admin.reports.stats.cost') }}</div>
              <div class="font-medium text-gray-900 dark:text-white">
                ${{ (report.stats?.total_cost ?? 0).toFixed(4) }}
              </div>
            </div>
          </div>
          <div v-if="modelEntries(report).length" class="mt-3 flex flex-wrap gap-1.5">
            <span
              v-for="[model, count] in modelEntries(report)"
              :key="model"
              class="rounded-full bg-gray-100 px-2 py-0.5 text-xs text-gray-600 dark:bg-gray-700 dark:text-gray-300"
            >
              {{ model }} × {{ count }}
            </span>
          </div>

          <div class="mt-3">
            <div class="mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
              {{ t('admin.reports.summary.title') }}
            </div>
            <div
              v-if="report.ai_summary"
              class="prose prose-sm max-w-none text-sm text-gray-700 dark:text-gray-200"
              v-html="renderMarkdown(report.ai_summary)"
            />
            <div v-else class="text-xs text-gray-400">
              {{ t('admin.reports.summary.empty') }}
            </div>
          </div>
        </div>
      </div>
    </div>
  </AppLayout>
</template>
