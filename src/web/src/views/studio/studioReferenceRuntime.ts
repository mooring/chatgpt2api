import { ref } from 'vue'
import { resolveReferenceImageSrc, uploadReferenceImage } from '@/api/uploads'
import type { StudioPreviewImage, StudioReference, StudioReferenceImage } from '@/components/studio/types'
import { createStudioId } from './studioConversationState'

const DEFAULT_MAX_REFERENCE_FILES = 8

export type StudioReferenceRuntimeOptions = {
  maxFiles?: number
}

// The upload endpoint accepts PNG/JPEG/WebP/GIF (magic-byte checked, 10MB).
function isImageFile(file: File) {
  return /image\/(png|jpeg|webp|gif)/.test(file.type) || /\.(gif|jpe?g|png|webp)$/i.test(file.name)
}

/** Upload the picked file right away; state keeps only {id, name, url}. */
export async function createStudioReferenceFromFile(file: File): Promise<StudioReference> {
  const uploaded = await uploadReferenceImage(file)
  return {
    id: createStudioId('source'),
    name: file.name || '参考图',
    url: uploaded.url,
  }
}

export function toStudioMessageReferenceImage(reference: StudioReference): StudioReferenceImage {
  return {
    id: reference.id,
    name: reference.name,
    url: reference.url,
    dataUrl: reference.dataUrl,
  }
}

/** Source string sent to image/chat/file entry points for a reference. */
export function studioReferenceSource(reference: StudioReferenceImage): string {
  return reference.url || reference.dataUrl || ''
}

export function useStudioReferenceRuntime(options: StudioReferenceRuntimeOptions = {}) {
  const maxFiles = options.maxFiles || DEFAULT_MAX_REFERENCE_FILES
  const references = ref<StudioReference[]>([])
  const preview = ref<StudioPreviewImage | null>(null)

  function attachmentNames() {
    return references.value.map((reference) => reference.name)
  }

  function messageReferenceImages(): StudioReferenceImage[] {
    return references.value
      .map(toStudioMessageReferenceImage)
      .filter((reference) => studioReferenceSource(reference))
      .slice(0, maxFiles)
  }

  function referenceUrls(): string[] {
    return references.value.map(studioReferenceSource).filter(Boolean).slice(0, maxFiles)
  }

  async function append(nextFiles: File[]) {
    const remaining = Math.max(0, maxFiles - references.value.length)
    const imageFiles = nextFiles.filter(isImageFile).slice(0, remaining)
    if (!imageFiles.length) return false

    for (const file of imageFiles) {
      const reference = await createStudioReferenceFromFile(file)
      references.value.push(reference)
    }
    return true
  }

  function remove(index: number) {
    references.value.splice(index, 1)
  }

  function clear() {
    references.value = []
  }

  async function open(reference: StudioReference) {
    const source = studioReferenceSource(reference)
    if (!source) return
    const src = await resolveReferenceImageSrc(source).catch(() => '')
    if (!src) return
    preview.value = {
      src,
      name: reference.name,
    }
  }

  function openPreview(src: string, name: string, localPath = '') {
    if (!src) return
    preview.value = { src, name, localPath }
  }

  function closePreview() {
    preview.value = null
  }

  return {
    references,
    preview,
    referenceUrls,
    attachmentNames,
    messageReferenceImages,
    append,
    remove,
    clear,
    open,
    openPreview,
    closePreview,
  }
}
