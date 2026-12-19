import { galleryApi, type GalleryHistoryImportItem, type GalleryHistoryImportResult } from '@/api/gallery'
import type { StudioConversation } from '@/components/studio/types'
import { errorMessage } from '@/lib/errorMessage'
import { getJsonPreference, preferenceKeys, setJsonPreference } from '@/lib/preferences'

const DATA_IMAGE_URL_RE = /data:image\/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]+/g
const MAX_CHUNK_IMAGES = 16
const MAX_CHUNK_CHARS = 12 * 1024 * 1024
const MAX_TRACKED_SIGNATURES = 1000

function dataUrlSignature(value: string): string {
  let h1 = 0x811c9dc5
  let h2 = 0x9e3779b9
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index)
    h1 = Math.imul(h1 ^ code, 0x01000193)
    h2 = Math.imul(h2 ^ code, 0x85ebca6b)
  }
  return `${value.length}:${(h1 >>> 0).toString(36)}:${(h2 >>> 0).toString(36)}`
}

export function extractStudioHistoryImageDataUrls(value: unknown): string[] {
  const found: string[] = []
  const seen = new Set<string>()
  const visit = (node: unknown) => {
    if (typeof node === 'string') {
      const matches = node.match(DATA_IMAGE_URL_RE)
      if (!matches) return
      for (const match of matches) {
        if (seen.has(match)) continue
        seen.add(match)
        found.push(match)
      }
      return
    }
    if (Array.isArray(node)) {
      node.forEach(visit)
      return
    }
    if (node && typeof node === 'object') {
      Object.values(node as Record<string, unknown>).forEach(visit)
    }
  }
  visit(value)
  return found
}

export function collectStudioHistoryImageDataUrls(conversations?: StudioConversation[]): string[] {
  const sources: unknown[] = []
  if (conversations?.length) sources.push(conversations)
  sources.push(getJsonPreference<unknown>(preferenceKeys.studioConversations, null))
  sources.push(getJsonPreference<unknown>(preferenceKeys.imageTaskConversations, null))
  return extractStudioHistoryImageDataUrls(sources)
}

function chunkDataUrls(urls: string[]): string[][] {
  const chunks: string[][] = []
  let current: string[] = []
  let currentChars = 0
  for (const url of urls) {
    if (current.length > 0 && (current.length >= MAX_CHUNK_IMAGES || currentChars + url.length > MAX_CHUNK_CHARS)) {
      chunks.push(current)
      current = []
      currentChars = 0
    }
    current.push(url)
    currentChars += url.length
  }
  if (current.length > 0) chunks.push(current)
  return chunks
}

function summarizeImport(imported: number, duplicated: number, failed: number, items: GalleryHistoryImportItem[]): string {
  let message = `导入完成：新增 ${imported} 张，跳过重复 ${duplicated} 张`
  if (failed <= 0) return message
  message += `，失败 ${failed} 张`
  const failures = items
    .map((item) => String(item.error || '').trim())
    .filter(Boolean)
    .slice(0, 3)
  if (failures.length > 0) message += `：${failures.join('；')}`
  return message
}

export async function importStoredStudioHistoryImages(options: {
  conversations?: StudioConversation[]
  onResult?: (result: GalleryHistoryImportResult) => void
  onError?: (message: string) => void
} = {}): Promise<GalleryHistoryImportResult | null> {
  const urls = collectStudioHistoryImageDataUrls(options.conversations)
  if (urls.length === 0) return null
  const signatures = new Map(urls.map((url) => [url, dataUrlSignature(url)]))
  const processed = new Set(getJsonPreference<string[]>(preferenceKeys.studioHistoryImportedImages, []))
  const pending = urls.filter((url) => !processed.has(signatures.get(url) || ''))
  if (pending.length === 0) return null

  const totals: GalleryHistoryImportResult = {
    imported: 0,
    duplicated: 0,
    failed: 0,
    items: [],
    message: '',
  }
  const errors: string[] = []
  let signaturesChanged = false

  for (const chunk of chunkDataUrls(pending)) {
    try {
      const result = await galleryApi.importHistoryImages(chunk)
      const imported = Number(result.imported || 0)
      const duplicated = Number(result.duplicated || 0)
      const failed = Number(result.failed || 0)
      totals.imported += imported
      totals.duplicated += duplicated
      totals.failed += failed
      totals.items.push(...(Array.isArray(result.items) ? result.items : []))
      if (failed === 0) {
        for (const url of chunk) processed.add(signatures.get(url) || '')
        signaturesChanged = true
      }
    } catch (error) {
      errors.push(errorMessage(error, '导入对话历史图片失败'))
      break
    }
  }

  if (signaturesChanged) {
    const signaturesList = Array.from(processed).filter(Boolean).slice(-MAX_TRACKED_SIGNATURES)
    setJsonPreference(preferenceKeys.studioHistoryImportedImages, signaturesList)
  }

  if (totals.imported > 0 || totals.duplicated > 0 || totals.failed > 0) {
    totals.message = summarizeImport(totals.imported, totals.duplicated, totals.failed, totals.items)
    options.onResult?.(totals)
  }
  if (errors.length > 0) {
    options.onError?.(errors.join('；'))
  }
  return totals
}
