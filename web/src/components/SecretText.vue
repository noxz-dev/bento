<script setup lang="ts">
import { ref } from 'vue'
import AppIcon from './AppIcon.vue'

/** A value to copy, hidden until asked for when it is a secret. */
const { value, what, secret, address } = defineProps<{ value: string; what: string; secret?: boolean; address?: boolean }>()
const shown = ref(!secret)
const said = ref('')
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
  <span class="value">
    <component :is="address ? 'span' : 'code'" v-if="shown" class="wrap-any text">{{ address ? value.replace(/^https?:\/\//, '') : value }}</component>
    <span v-else class="dots" aria-hidden="true">••••••••</span>
    <span class="tools">
      <button v-if="secret" type="button" class="btn quiet icon" :aria-label="shown ? `Hide ${what}` : `Show ${what}`" @click="shown = !shown"><AppIcon :name="shown ? 'eye-off' : 'eye'" /></button>
      <button type="button" class="btn quiet icon" :aria-label="`Copy ${what}`" @click="copy"><AppIcon :name="said === 'Copied' ? 'check' : 'copy'" /></button>
    </span>
    <span role="status" :class="said && said !== 'Copied' ? 'hint' : 'sr-only'">{{ said }}</span>
  </span>
</template>

<style scoped>
.value { display: flex; align-items: center; gap: 0.35rem; }
.text { min-width: 0; }
.dots { letter-spacing: 0.1em; color: var(--color-text-secondary); }
.tools { display: inline-flex; }
.btn.icon { min-height: 1.75rem; width: 1.75rem; }
@media (pointer: coarse) { .btn.icon { min-height: 2.5rem; width: 2.5rem; } }
</style>
