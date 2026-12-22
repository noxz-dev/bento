<script setup lang="ts">
import { computed, ref } from 'vue'
import { httpUrl } from '../access.ts'
import AppIcon from './AppIcon.vue'

/** A value to copy, hidden until asked for when it is a secret. */
const { value, what, secret, address } = defineProps<{ value: string; what: string; secret?: boolean; address?: boolean }>()
const shown = ref(!secret)
const said = ref('')
const copied = computed(() => said.value === 'Copied')
let timer: ReturnType<typeof setTimeout>
async function copy() {
  try {
    await navigator.clipboard.writeText(value)
    said.value = 'Copied'
  } catch {
    shown.value = true
    said.value = 'Select the text to copy it'
  }
  clearTimeout(timer)
  timer = setTimeout(() => { said.value = '' }, 2000)
}
</script>

<template>
  <span class="flex min-w-0 items-center gap-1">
    <a v-if="address && httpUrl(value)" :href="value" target="_blank" rel="noopener" class="link relative min-w-0 truncate" :title="value">{{ value.replace(/^https?:\/\//, '') }}<span class="sr-only">, opens in a new tab</span></a>
    <code v-else-if="shown" class="code min-w-0 wrap-anywhere">{{ value }}</code>
    <span v-else class="quiet tracking-widest" aria-hidden="true">••••••••</span>
    <button v-if="secret" type="button" class="icon-button ml-auto size-7" :aria-label="shown ? `Hide ${what}` : `Show ${what}`" :title="shown ? 'Hide' : 'Show'" @click="shown = !shown"><AppIcon :name="shown ? 'eye-off' : 'eye'" small /></button>
    <button type="button" class="icon-button size-7" :class="[!secret && 'ml-auto', copied && 'text-accent-700 dark:text-accent-400']" :aria-label="`Copy ${what}`" title="Copy" @click="copy"><span class="swap" :data-on="copied || undefined"><AppIcon name="copy" small /><AppIcon name="check" small /></span></button>
    <span role="status" :class="said && !copied ? 'hint' : 'sr-only'">{{ said }}</span>
  </span>
</template>
