<template>
  <p v-if="text" class="text-[11px] leading-4 text-amber-600 dark:text-amber-400">
    {{ text }}
  </p>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'

import type { Account } from '@/api/accounts'
import { accountCooldownText } from './viewUtils'

const props = defineProps<{
  item: Account
}>()

const nowMs = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined

onMounted(() => {
  timer = setInterval(() => {
    nowMs.value = Date.now()
  }, 30_000)
})
onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})

const text = computed(() => accountCooldownText(props.item, nowMs.value))
</script>
