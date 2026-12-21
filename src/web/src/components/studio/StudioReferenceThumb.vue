<template>
  <img v-if="resolvedSrc" :src="resolvedSrc" :alt="alt" loading="lazy" />
  <Icon v-else icon="lucide:image" class="h-5 w-5" />
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { Icon } from '@iconify/vue'
import { resolveReferenceImageSrc } from '@/api/uploads'

const props = defineProps<{
  /** Upload URL (/api/uploads/...) or legacy data URL. */
  source?: string
  alt?: string
}>()

const resolvedSrc = ref('')

watch(
  () => props.source,
  async (source) => {
    resolvedSrc.value = ''
    if (!source) return
    try {
      const resolved = await resolveReferenceImageSrc(source)
      if (props.source === source) resolvedSrc.value = resolved
    } catch {
      if (props.source === source) resolvedSrc.value = ''
    }
  },
  { immediate: true },
)
</script>
