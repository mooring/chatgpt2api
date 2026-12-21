import { watch, type Ref } from 'vue'

import { usePageDebouncedAction, usePageVisibilityReload } from '@/composables/usePageQuery'
import type { PageRuntime } from '@/composables/usePageRuntime'
import {
  getNumberPreference,
  getStringPreference,
  preferenceKeys,
  setNumberPreference,
  setStringPreference,
} from '@/lib/preferences'

type AccountsViewMode = 'list' | 'cards'

type AccountPageLifecycleRuntimeOptions = {
  runtime: PageRuntime
  viewMode: Ref<AccountsViewMode>
  pageSize: Ref<number>
  currentPage: Ref<number>
  keyword: Ref<string>
  statusFilter: Ref<string>
  groupFilter: Ref<string>
  memoryFilter: Ref<string>
  pageSizeDefault: number
  pageSizeOptions: readonly number[]
  reloadTimerKey: string
  loadData: (options?: { silentErrorToast?: boolean }) => Promise<void> | void
  loadGroups: (options?: { silentErrorToast?: boolean }) => Promise<void> | void
  invalidateData: () => void
  invalidateGroups: () => void
  clearSelection: () => void
  clearPageSelection: () => void
  shouldSkipRefresh: () => boolean
}

// Automatic refreshes (page re-activation / visibility return) are gated
// while a modal is open or an operation is running, and throttled to at
// most one per 2s; a gated/throttled request stays pending and fires once
// the gate opens and the throttle window passes. Manual refresh() and
// filter-driven reloads are not throttled.
const AUTO_REFRESH_THROTTLE_MS = 2000

export function useAccountPageLifecycleRuntime(options: AccountPageLifecycleRuntimeOptions) {
  let ready = false
  let lastAutoRefreshAt = 0
  let autoRefreshPending = false
  const autoRefreshTimerKey = `${options.reloadTimerKey}:auto-refresh`
  const listReloadDebounce = usePageDebouncedAction({
    runtime: options.runtime,
    key: options.reloadTimerKey,
    delayMs: 0,
    shouldRun: () => ready,
    action: () => {
      void options.loadData({ silentErrorToast: true })
    },
  })

  function scheduleListReload(delay = 0) {
    listReloadDebounce.schedule(delay)
  }

  function clearListReloadTimer() {
    listReloadDebounce.clear()
  }

  function applyPreferences() {
    const storedViewMode = getStringPreference(preferenceKeys.accountsViewMode)
    if (storedViewMode === 'list' || storedViewMode === 'cards') {
      options.viewMode.value = storedViewMode
    }
    options.pageSize.value = getNumberPreference(preferenceKeys.accountsPageSize, options.pageSizeDefault, {
      allowed: options.pageSizeOptions,
    })
  }

  function setViewMode(mode: AccountsViewMode) {
    options.viewMode.value = mode
    setStringPreference(preferenceKeys.accountsViewMode, mode)
  }

  function invalidate() {
    options.invalidateData()
    options.invalidateGroups()
    clearListReloadTimer()
    options.runtime.clearTimer(autoRefreshTimerKey)
  }

  async function refresh(silentErrorToast = true) {
    await Promise.all([
      options.loadData({ silentErrorToast }),
      options.loadGroups({ silentErrorToast }),
    ])
  }

  function requestAutoRefresh() {
    if (options.shouldSkipRefresh()) {
      autoRefreshPending = true
      return
    }
    const waitMs = lastAutoRefreshAt + AUTO_REFRESH_THROTTLE_MS - Date.now()
    if (waitMs > 0) {
      autoRefreshPending = true
      options.runtime.setTimer(autoRefreshTimerKey, waitMs, () => {
        if (autoRefreshPending) requestAutoRefresh()
      })
      return
    }
    autoRefreshPending = false
    lastAutoRefreshAt = Date.now()
    void refresh(true)
  }

  // Re-trigger a pending automatic refresh as soon as the modal/operation
  // gate opens (the throttle check inside requestAutoRefresh still applies).
  watch(
    () => options.shouldSkipRefresh(),
    (skipped) => {
      if (!skipped && autoRefreshPending) requestAutoRefresh()
    },
  )

  watch(
    [options.keyword, options.statusFilter, options.groupFilter, options.memoryFilter],
    () => {
      options.clearSelection()
      if (options.currentPage.value !== 1) {
        options.currentPage.value = 1
        return
      }
      scheduleListReload(200)
    },
  )

  watch(options.pageSize, () => {
    setNumberPreference(preferenceKeys.accountsPageSize, options.pageSize.value)
    options.clearSelection()
    if (options.currentPage.value !== 1) {
      options.currentPage.value = 1
      return
    }
    scheduleListReload()
  })

  watch(options.currentPage, () => {
    options.clearPageSelection()
  })

  options.runtime.onActivate(({ initial }) => {
    if (initial) {
      void (async () => {
        applyPreferences()
        lastAutoRefreshAt = Date.now()
        await refresh(true)
        ready = true
      })()
      return
    }
    requestAutoRefresh()
  })

  options.runtime.onDeactivate(() => {
    invalidate()
  })

  usePageVisibilityReload({
    runtime: options.runtime,
    invalidate,
    reload: () => requestAutoRefresh(),
    shouldReload: () => !options.shouldSkipRefresh(),
  })

  return {
    setViewMode,
    scheduleListReload,
    clearListReloadTimer,
    invalidate,
    refresh,
  }
}
