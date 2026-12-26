<template>
  <div class="page-wrap">
    <div class="section-card">
      <div class="section-header">
        <div class="title-group">
          <el-button :icon="Back" link @click="$router.push('/tasks')">返回</el-button>
          <h3 class="section-title">任务 #{{ taskId }}</h3>
          <el-tag :type="statusType(task.status)">{{ statusLabel(task.status) }}</el-tag>
          <el-tag type="info">{{ archLabel(task.arch) }}</el-tag>
          <el-tag size="small">{{ modeLabel(task.mode) }}</el-tag>
          <el-tag v-if="task.retry_count" size="small" type="warning">已重试 {{ task.retry_count }} 次</el-tag>
        </div>
        <div class="section-actions">
          <el-button v-if="canCancel" type="danger" plain @click="onCancel">取消任务</el-button>
          <el-button v-if="canRetry" type="primary" plain :loading="retrying" @click="onRetry">重试</el-button>
          <el-button :icon="Refresh" @click="reload">刷新</el-button>
        </div>
      </div>

      <!-- 统计 -->
      <div class="stats-row">
        <div class="stat-card"><div class="stat-label">总数</div><div class="stat-value">{{ task.total || 0 }}</div></div>
        <div class="stat-card"><div class="stat-label">成功</div><div class="stat-value">{{ task.succeeded || 0 }}</div></div>
        <div class="stat-card"><div class="stat-label">失败</div><div class="stat-value">{{ task.failed || 0 }}</div></div>
        <div class="stat-card"><div class="stat-label">跳过</div><div class="stat-value">{{ task.skipped || 0 }}</div></div>
      </div>

      <el-progress
        :percentage="progress"
        :status="progressStatus"
        :stroke-width="10"
        style="margin-bottom: var(--space-lg)"
      />

      <!-- 双栏:items + 日志 -->
      <div class="dual-pane">
        <div class="pane">
          <div class="pane-title">镜像明细</div>
          <div class="target-groups">
            <div v-for="g in groupedItems" :key="g.key" class="target-group">
              <div class="group-header">
                <span class="group-name">{{ g.label }}</span>
                <span class="group-stats">
                  {{ g.stats.success }} 成功 / {{ g.stats.failed }} 失败 / {{ g.stats.total }} 条
                </span>
              </div>
              <el-table :data="g.items" size="small" border>
                <el-table-column label="源镜像" min-width="200">
                  <template #default="{ row }">
                    <span class="cell-mono">{{ row.source_ref }}</span>
                  </template>
                </el-table-column>
                <el-table-column label="目标镜像" min-width="200">
                  <template #default="{ row }">
                    <span class="cell-mono dst">{{ row.target_ref }}</span>
                  </template>
                </el-table-column>
                <el-table-column label="状态" width="80">
                  <template #default="{ row }">
                    <el-tag size="small" :type="itemStatusType(row.status)">{{ itemStatusLabel(row.status) }}</el-tag>
                  </template>
                </el-table-column>
                <el-table-column label="信息" min-width="120">
                  <template #default="{ row }">
                    <el-tooltip v-if="row.error" :content="row.error" placement="top">
                      <span class="cell-muted ellipsis">{{ row.error }}</span>
                    </el-tooltip>
                    <span v-else-if="row.digest" class="cell-muted ellipsis">{{ row.digest.slice(0, 19) }}…</span>
                    <span v-else class="cell-muted">—</span>
                  </template>
                </el-table-column>
              </el-table>
            </div>
            <div v-if="!groupedItems.length" class="log-empty" style="color: var(--color-text-muted)">暂无明细</div>
          </div>
        </div>

        <div class="pane">
          <div class="pane-title">
            实时日志
            <el-button link size="small" @click="autoScroll = !autoScroll">
              {{ autoScroll ? '暂停滚动' : '恢复滚动' }}
            </el-button>
          </div>
          <div class="log-box" ref="logBox">
            <div v-if="!logs.length" class="log-empty">等待日志输出…</div>
            <div v-for="(l, i) in logs" :key="i" class="log-line" :class="l.level">{{ l.text }}</div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, reactive, computed, onMounted, onUnmounted, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Back, Refresh } from '@element-plus/icons-vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { taskAPI, registryAPI } from '@/api'
import { useAuthStore } from '@/stores/auth'
import dayjs from 'dayjs'

const route = useRoute()
const router = useRouter()
const authStore = useAuthStore()
const taskId = Number(route.params.id)
// 非法任务 id(非数字)直接回列表:NaN 进入请求会导致轮询每 3s 循环报错。
if (!Number.isInteger(taskId) || taskId <= 0) {
  router.replace('/tasks')
  throw new Error('invalid task id')
}

const task = reactive({
  id: taskId, status: 'pending', total: 0, succeeded: 0, failed: 0, skipped: 0, retry_count: 0,
  mode: '', arch: '', target_project: '', started_at: null, finished_at: null,
})
const items = ref([])
const registryNames = ref({}) // registryID -> 名称(分组标题用)
const logs = ref([])
const autoScroll = ref(true)
const logBox = ref(null)

let abortCtrl = null
let pollTimer = null

const progress = computed(() => {
  if (!task.total) return 0
  return Math.round(((task.succeeded + task.failed + task.skipped) / task.total) * 100)
})
const progressStatus = computed(() => {
  if (task.status === 'success') return 'success'
  if (task.status === 'failed') return 'exception'
  return ''
})
const canCancel = computed(() => task.status === 'running' || task.status === 'pending')
// 失败/已取消的任务可手动重试:只重新执行未成功的明细,已成功的保持不动。
const canRetry = computed(() => task.status === 'failed' || task.status === 'canceled')
const retrying = ref(false)

// 明细按目标仓库分组(多目标任务一组一个目标;单目标任务也只有一组)。
// target_registry_id 为 0 的旧数据回退任务级 target_registry_id。
const groupedItems = computed(() => {
  const groups = []
  const index = new Map()
  for (const it of items.value) {
    const tid = it.target_registry_id || task.target_registry_id || 0
    if (!index.has(tid)) {
      const first = items.value.find((x) => (x.target_registry_id || task.target_registry_id || 0) === tid)
      const host = (first?.target_ref || '').split('/')[0] || '—'
      const g = {
        key: tid,
        label: registryNames.value[tid] ? `${registryNames.value[tid]} (${host})` : `目标 ${host}`,
        items: [],
        stats: { total: 0, success: 0, failed: 0 },
      }
      index.set(tid, g)
      groups.push(g)
    }
    const g = index.get(tid)
    g.items.push(it)
    g.stats.total++
    if (it.status === 'success') g.stats.success++
    else if (it.status === 'failed') g.stats.failed++
  }
  return groups
})

async function reload() {
  const res = await taskAPI.get(taskId)
  const body = res.data ?? res
  Object.assign(task, {
    status: body.status, total: body.total, succeeded: body.succeeded, failed: body.failed, skipped: body.skipped,
    retry_count: body.retry_count || 0,
    mode: body.mode, arch: body.arch, target_project: body.target_project,
    target_registry_id: body.target_registry_id,
    started_at: body.started_at, finished_at: body.finished_at,
  })
  items.value = body.items || []
}

async function onCancel() {
  try {
    await ElMessageBox.confirm('确定取消该任务吗？', '提示', { type: 'warning' })
  } catch {
    return // 用户点了取消
  }
  await taskAPI.cancel(taskId)
  ElMessage.success('已请求取消')
}

// 手动重试:服务端把未成功的明细重置入队后,本页清掉上一轮日志、重新拉 SSE 续看进度。
async function onRetry() {
  const pending = (items.value || []).filter((it) => it.status !== 'success').length
  try {
    await ElMessageBox.confirm(`确定重试该任务吗？将重新执行 ${pending} 条未成功的镜像，已成功的不再推送。`, '提示', { type: 'warning' })
  } catch {
    return // 用户点了取消
  }
  retrying.value = true
  try {
    const res = await taskAPI.retry(taskId)
    const body = res.data ?? res
    stopStream()
    if (pollTimer) {
      clearInterval(pollTimer)
      pollTimer = null
    }
    streamRetries = 0
    logs.value = []
    pushLog(body?.message || '已重新入队', 'info')
    await reload()
    startStream()
  } finally {
    retrying.value = false
  }
}

// SSE:用 fetch + ReadableStream 手动解析 text/event-stream(EventSource 不支持自定义 Authorization 头)。
// 断流重连:反向代理超时/服务端重启常表现为"干净关闭"(done=true)而非网络错误,
// 任务未到终态时延时重连,连续失败过多次降级轮询——否则进度与日志会永久停更。
let streamRetries = 0
let retryTimer = null
function scheduleStreamRetry() {
  if (['success', 'failed', 'canceled'].includes(task.status)) return
  if (streamRetries++ >= 5) {
    startPolling()
    return
  }
  // 记录 timer id:onUnmounted 时清掉,避免卸载 3s 后仍拉起新的 SSE 连接泄漏。
  retryTimer = setTimeout(() => {
    retryTimer = null
    if (!['success', 'failed', 'canceled'].includes(task.status)) startStream()
  }, 3000)
}

function startStream() {
  abortCtrl = new AbortController()
  const token = authStore.token
  fetch(`/api/tasks/${taskId}/stream`, {
    headers: { Authorization: `Bearer ${token}`, Accept: 'text/event-stream' },
    signal: abortCtrl.signal,
  })
    .then(async (resp) => {
      if (!resp.ok || !resp.body) {
        // 鉴权失败或任务不存在,降级为轮询。
        startPolling()
        return
      }
      const reader = resp.body.getReader()
      const decoder = new TextDecoder('utf-8')
      let buffer = ''
      while (true) {
        const { value, done } = await reader.read()
        if (done) break
        buffer += decoder.decode(value, { stream: true })
        // SSE 帧以空行分隔。
        let idx
        while ((idx = buffer.indexOf('\n\n')) >= 0) {
          const frame = buffer.slice(0, idx)
          buffer = buffer.slice(idx + 2)
          handleFrame(frame)
        }
      }
      // 流被服务端/代理正常关闭:任务没到终态就重连,而不是让页面冻结。
      scheduleStreamRetry()
    })
    .catch(() => {
      // 网络中断等情况,同样先尝试重连,多次失败后由其内部降级轮询。
      scheduleStreamRetry()
    })
}

function handleFrame(frame) {
  let eventName = 'message'
  let dataStr = ''
  for (const line of frame.split('\n')) {
    if (line.startsWith(':')) continue // 注释/心跳
    if (line.startsWith('event:')) eventName = line.slice(6).trim()
    else if (line.startsWith('data:')) dataStr += line.slice(5).trim()
  }
  if (!dataStr) return
  let payload
  try {
    payload = JSON.parse(dataStr)
  } catch {
    return
  }
  applyEvent(eventName, payload)
}

function applyEvent(eventName, payload) {
  switch (eventName) {
    case 'snapshot':
      streamRetries = 0 // 成功收到快照说明链路恢复,重置重连计数。
      if (payload?.data) {
        const d = payload.data
        Object.assign(task, {
          status: d.status, total: d.total, succeeded: d.succeeded, failed: d.failed, skipped: d.skipped,
          retry_count: d.retry_count || 0,
          mode: d.mode, arch: d.arch, target_project: d.target_project,
        })
        items.value = d.items || items.value
      }
      break
    case 'task_started':
      task.status = 'running'
      pushLog('任务开始执行', 'info', payload.time)
      break
    case 'item_started':
      updateItem(payload.item_id, { status: 'running' })
      pushLog(`▶ ${payload.source_ref} → ${payload.target_ref}`, '', payload.time)
      break
    case 'item_progress':
      if (payload.message) pushLog(`   ${payload.message}`, 'muted', payload.time)
      break
    case 'item_success':
      updateItem(payload.item_id, { status: 'success', digest: payload.data?.digest || '' })
      recountFromItems()
      pushLog(`✓ 成功 ${payload.target_ref}`, 'success', payload.time)
      break
    case 'item_failed':
      updateItem(payload.item_id, { status: payload.message === '已取消' ? 'skipped' : 'failed', error: payload.message })
      recountFromItems()
      if (payload.message === '已取消') {
        pushLog(`✗ 已取消 ${payload.target_ref || payload.source_ref}`, 'muted', payload.time)
      } else {
        pushLog(`✗ 失败 ${payload.target_ref || payload.source_ref} — ${payload.message}`, 'error', payload.time)
      }
      break
    case 'task_finished':
      if (payload.data) {
        Object.assign(task, {
          status: payload.data.status,
          succeeded: payload.data.succeeded,
          failed: payload.data.failed,
          skipped: payload.data.skipped,
        })
      }
      pushLog(`任务结束: ${statusLabel(task.status)}`, task.status === 'success' ? 'success' : 'error', payload.time)
      stopStream()
      reload()
      break
  }
}

function updateItem(itemId, patch) {
  const it = items.value.find((x) => x.id === itemId)
  if (it) Object.assign(it, patch)
}

// 从明细实际状态重算任务计数(替代自增):SSE 历史回放会重复送达已处理过的事件,
// 自增会把计数翻倍,按明细重算则天然幂等。
function recountFromItems() {
  let s = 0, f = 0, k = 0
  for (const it of items.value) {
    if (it.status === 'success') s++
    else if (it.status === 'failed') f++
    else if (it.status === 'skipped') k++
  }
  task.succeeded = s
  task.failed = f
  task.skipped = k
}

function pushLog(text, level = '', ts = null) {
  // 优先用事件携带的服务端时间(实时事件为执行时刻,回放事件为真实执行时间);
  // 无事件时间的兜底用本机当前时间。
  const t = ts ? dayjs(ts).format('HH:mm:ss') : dayjs().format('HH:mm:ss')
  logs.value.push({ text: `[${t}] ${text}`, level })
  if (logs.value.length > 2000) logs.value.splice(0, logs.value.length - 2000)
  if (autoScroll.value) {
    nextTick(() => {
      if (logBox.value) logBox.value.scrollTop = logBox.value.scrollHeight
    })
  }
}

function startPolling() {
  if (pollTimer) return
  pollTimer = setInterval(async () => {
    try {
      await reload()
    } catch {
      // 网络错误忽略,下一轮重试;避免未处理 rejection 每 3s 报错。
    }
    if (['success', 'failed', 'canceled'].includes(task.status)) {
      clearInterval(pollTimer)
      pollTimer = null
    }
  }, 3000)
}

function stopStream() {
  if (abortCtrl) {
    abortCtrl.abort()
    abortCtrl = null
  }
}

function statusType(s) {
  return { pending: 'info', running: 'warning', success: 'success', failed: 'danger', canceled: 'info' }[s] || ''
}
function statusLabel(s) {
  return { pending: '待执行', running: '进行中', success: '成功', failed: '失败', canceled: '已取消' }[s] || s
}
function archLabel(a) {
  return { amd64: '仅 AMD64', arm64: '仅 ARM64', amd64arm64: 'AMD64+ARM64', all: '所有架构' }[a] || a || '仅 AMD64'
}
function modeLabel(m) {
  return { flat: '① 扁平', preserve_path: '② 保持路径', replace_host: '③ 换地址' }[m] || m
}
function itemStatusType(s) {
  return { pending: 'info', running: 'warning', success: 'success', failed: 'danger', skipped: 'info' }[s] || ''
}
function itemStatusLabel(s) {
  return { pending: '等待', running: '同步中', success: '成功', failed: '失败', skipped: '跳过' }[s] || s
}

onMounted(async () => {
  await reload()
  startStream()
  // 仓库名称映射(分组标题展示用);拉取失败时分组标题回退显示目标 host。
  try {
    const res = await registryAPI.list()
    const list = res.data ?? res ?? []
    const m = {}
    for (const r of list) m[r.id] = r.name
    registryNames.value = m
  } catch { /* 忽略 */ }
})
onUnmounted(() => {
  stopStream()
  if (retryTimer) clearTimeout(retryTimer)
  if (pollTimer) clearInterval(pollTimer)
})
</script>

<style scoped>
.page-wrap { max-width: var(--max-width); margin: 0 auto; }
.section-card {
  background: var(--color-bg-card);
  border-radius: var(--radius-lg);
  border: 1px solid var(--color-border-light);
  box-shadow: var(--shadow-sm);
  padding: var(--space-lg);
}
.section-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: var(--space-md);
  flex-wrap: wrap;
  gap: var(--space-sm);
}
.title-group { display: flex; align-items: center; gap: var(--space-sm); }
.section-title { margin: 0; font-size: 16px; font-weight: 600; color: var(--color-text-primary); }
.section-actions { display: flex; gap: var(--space-sm); }
.stats-row {
  display: grid;
  grid-template-columns: repeat(4, 1fr);
  gap: var(--space-md);
  margin-bottom: var(--space-md);
}
.stat-card {
  padding: 14px 18px;
  background: var(--color-bg-muted);
  border-radius: var(--radius-md);
  border: 1px solid var(--color-border-light);
}
.stat-label { font-size: 12px; color: var(--color-text-muted); }
.stat-value { font-size: 22px; font-weight: 700; line-height: 1; margin-top: 4px; }
.dual-pane {
  display: grid;
  grid-template-columns: 1.2fr 1fr;
  gap: var(--space-md);
}
.pane {
  background: var(--color-bg-card);
  border: 1px solid var(--color-border-light);
  border-radius: var(--radius-md);
  padding: var(--space-sm);
  /* grid 子项默认 min-width:auto,长报错行会把列撑出横向溢出 */
  min-width: 0;
  overflow: hidden;
}
.pane-title {
  font-size: 13px;
  font-weight: 600;
  color: var(--color-text-secondary);
  margin-bottom: var(--space-sm);
  display: flex;
  align-items: center;
  justify-content: space-between;
}
.cell-mono { font-family: var(--font-mono); font-size: 11.5px; word-break: break-all; }
.target-groups { max-height: 420px; overflow-y: auto; display: flex; flex-direction: column; gap: var(--space-md); }
.target-group { display: flex; flex-direction: column; gap: var(--space-xs); }
.group-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-sm);
  padding: 2px 4px;
}
.group-name { font-size: 13px; font-weight: 600; color: var(--color-text-primary); }
.group-stats { font-size: 12px; color: var(--color-text-muted); white-space: nowrap; }
.cell-mono.dst { color: var(--color-primary); }
.cell-muted { color: var(--color-text-muted); font-size: 11.5px; }
.ellipsis { display: inline-block; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.log-box {
  height: 420px;
  width: 100%;
  max-width: 100%;
  overflow-y: auto;
  overflow-x: hidden;
  background: #0f172a;
  border-radius: var(--radius-sm);
  padding: var(--space-sm);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.6;
}
.log-empty { color: #64748b; padding: var(--space-sm); }
.log-line { color: #e2e8f0; white-space: pre-wrap; word-break: break-all; }
.log-line.success { color: #4ade80; }
.log-line.error { color: #f87171; }
.log-line.muted { color: #94a3b8; }
.log-line.info { color: #60a5fa; }
@media (max-width: 992px) {
  .dual-pane { grid-template-columns: 1fr; }
  .stats-row { grid-template-columns: repeat(2, 1fr); }
}
</style>
