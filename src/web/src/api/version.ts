import apiClient from './client'
import type { VersionInfoResponse } from '@/types/api'

function toVersionInfo(payload: { version?: string }): VersionInfoResponse {
  const version = String(payload.version || '').trim()
  return {
    version,
    tag: version.startsWith('v') ? version : `v${version}`,
    commit: '',
  }
}

export const versionApi = {
  async current() {
    const payload = await apiClient.get<never, { version: string }>('/version')
    return toVersionInfo(payload)
  },
}
