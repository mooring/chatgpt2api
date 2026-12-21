import apiClient, { getAuthToken } from './client'

export interface UploadedReferenceImage {
  name: string
  url: string
  content_type: string
  size: number
}

const apiBaseUrl = String(import.meta.env.VITE_API_URL || '').replace(/\/+$/, '')

export function isUploadUrl(value: string | undefined | null): boolean {
  return Boolean(value && /^\/api\/uploads\/[0-9a-f]{64}\.(png|jpg|webp|gif)$/.test(value.trim()))
}

/** Upload one reference image immediately; state/history keep only the URL. */
export async function uploadReferenceImage(file: File): Promise<UploadedReferenceImage> {
  const form = new FormData()
  form.append('file', file, file.name || 'reference.png')
  const response = await apiClient.post<FormData, unknown>('/api/uploads', form)
  const raw = (response || {}) as Partial<UploadedReferenceImage>
  const url = String(raw.url || '').trim()
  const name = String(raw.name || '').trim()
  if (!isUploadUrl(url) || !name) {
    throw new Error('参考图上传失败：服务器未返回图片地址')
  }
  return {
    name,
    url,
    content_type: String(raw.content_type || file.type || 'image/png'),
    size: Number(raw.size || file.size || 0),
  }
}

// Upload reads require the Authorization header, which <img> cannot send,
// so display goes through fetch -> blob URL. Blob URLs are cached per
// upload URL for the page lifetime (bounded by distinct references shown).
const blobUrlCache = new Map<string, Promise<string>>()

export function fetchUploadBlobUrl(url: string): Promise<string> {
  const clean = url.trim()
  const cached = blobUrlCache.get(clean)
  if (cached) return cached
  const pending = (async () => {
    const token = getAuthToken()
    const response = await fetch(`${apiBaseUrl}${clean}`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    })
    if (!response.ok) {
      throw new Error(`参考图读取失败：HTTP ${response.status}`)
    }
    const blob = await response.blob()
    if (!blob.size) throw new Error('参考图内容为空')
    return URL.createObjectURL(blob)
  })()
  blobUrlCache.set(clean, pending)
  pending.catch(() => {
    if (blobUrlCache.get(clean) === pending) blobUrlCache.delete(clean)
  })
  return pending
}

/**
 * Resolve a stored reference source to something an <img> can display:
 * legacy data URLs pass through, upload URLs become authenticated blob URLs.
 */
export async function resolveReferenceImageSrc(source: string | undefined | null): Promise<string> {
  const clean = String(source || '').trim()
  if (!clean) return ''
  if (isUploadUrl(clean)) return fetchUploadBlobUrl(clean)
  return clean
}
