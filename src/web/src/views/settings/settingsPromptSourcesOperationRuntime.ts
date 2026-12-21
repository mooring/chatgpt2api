import type { Ref } from 'vue'

import type { PromptLibraryView, PromptSource } from '@/api/prompts'
import { useOperationProgressRuntime } from '@/composables/useOperationProgressRuntime'
import { errorMessage } from '@/lib/errorMessage'

type SettingsPromptSourcesOperationRuntimeOptions = {
  sources: Readonly<Ref<PromptSource[]>>
  refreshSources: () => Promise<PromptLibraryView>
  refreshSource: (id: string) => Promise<PromptLibraryView>
  refreshFailedSources: () => Promise<PromptLibraryView>
}

export function useSettingsPromptSourcesOperationRuntime(
  options: SettingsPromptSourcesOperationRuntimeOptions,
) {
  const progressRuntime = useOperationProgressRuntime()
  const operationProgress = progressRuntime.state

  function sourceSucceeded(source: PromptSource | undefined) {
    return source !== undefined && source.sync_state !== 'failed' && !source.last_error
  }

  function syncedMessage(source: PromptSource) {
    return `已同步 ${source.prompt_count} 条提示词`
  }

  async function refreshAllSources() {
    const sourceCount = options.sources.value.length
    await progressRuntime.start({
      title: '更新提示词快照',
      subtitle: sourceCount > 0 ? `${sourceCount} 个词源` : '',
      total: 1,
      message: '正在从上游下载并更新本地快照...',
    })
    try {
      const result = await options.refreshSources()
      const summary = result.sync_summary
      for (const sourceError of result.source_errors || []) {
        progressRuntime.record({
          label: sourceError.name || sourceError.id || '提示词源',
          message: sourceError.error || '同步失败',
          tone: 'danger',
        })
      }
      if (summary.tone === 'danger') progressRuntime.fail(summary.message, 1)
      else if (summary.tone === 'warning') progressRuntime.warn(summary.message, 1)
      else progressRuntime.succeed(summary.message, 1)
      return result
    } catch (error) {
      progressRuntime.fail(errorMessage(error, '提示词源更新失败'))
      return null
    }
  }

  async function refreshSingleSource(source: PromptSource) {
    const label = source.name || source.id || '提示词源'
    await progressRuntime.start({
      title: '同步提示词源',
      subtitle: label,
      total: 1,
      message: `正在从上游同步 ${label}...`,
    })
    try {
      const result = await options.refreshSource(source.id)
      const updated = result.sources.find((item) => item.id === source.id)
      if (!updated || !sourceSucceeded(updated)) {
        const message = updated?.last_error || updated?.sync_message || '同步失败'
        progressRuntime.record({ label, message, tone: 'danger' })
        progressRuntime.fail(message, 1)
        return result
      }
      const message = syncedMessage(updated)
      progressRuntime.record({ label, message, tone: 'success' })
      progressRuntime.succeed(message, 1)
      return result
    } catch (error) {
      progressRuntime.fail(errorMessage(error, '提示词源同步失败'))
      return null
    }
  }

  async function refreshFailedSources() {
    const targets = options.sources.value.filter((source) => source.enabled && source.sync_state === 'failed')
    if (targets.length === 0) return null

    await progressRuntime.start({
      title: '只同步失败提示词源',
      subtitle: `${targets.length} 个失败源`,
      total: targets.length,
      message: `正在重新同步 ${targets.length} 个失败词源...`,
    })
    try {
      const result = await options.refreshFailedSources()
      let failedCount = 0
      for (const target of targets) {
        const label = target.name || target.id || '提示词源'
        const updated = result.sources.find((item) => item.id === target.id)
        if (!updated || !sourceSucceeded(updated)) {
          failedCount += 1
          progressRuntime.record({
            label,
            message: updated?.last_error || updated?.sync_message || '同步失败',
            tone: 'danger',
          })
          continue
        }
        progressRuntime.record({
          label,
          message: syncedMessage(updated),
          tone: 'success',
        })
      }
      const succeededCount = targets.length - failedCount
      const message = `失败词源同步完成：成功 ${succeededCount}，失败 ${failedCount}`
      if (failedCount === 0) progressRuntime.succeed(message, targets.length)
      else if (failedCount === targets.length) progressRuntime.fail(message, targets.length)
      else progressRuntime.warn(message, targets.length)
      return result
    } catch (error) {
      progressRuntime.fail(errorMessage(error, '失败词源同步失败'))
      return null
    }
  }

  return {
    operationProgress,
    refreshAllSources,
    refreshSingleSource,
    refreshFailedSources,
    closeOperationProgress: progressRuntime.close,
  }
}
