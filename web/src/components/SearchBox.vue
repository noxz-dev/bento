<script setup lang="ts">
import { onMounted, onUnmounted, useTemplateRef } from 'vue'
import AppIcon from './AppIcon.vue'

/** `slash` lets the / key lead here from the whole page. */
const { slash } = defineProps<{ label: string; placeholder: string; slash?: boolean }>()
const text = defineModel<string>({ required: true })
const input = useTemplateRef('input')

function onKey(e: KeyboardEvent) {
  if (e.key !== '/' || e.metaKey || e.ctrlKey || (e.target as HTMLElement).closest('input:not([type=checkbox], [type=radio]), textarea, select, dialog')) return
  e.preventDefault()
  input.value!.focus()
}
if (slash) {
  onMounted(() => addEventListener('keydown', onKey))
  onUnmounted(() => removeEventListener('keydown', onKey))
}
</script>

<template>
  <div class="search-box">
    <AppIcon name="search" small />
    <input ref="input" v-model="text" type="search" :aria-label="label" autocomplete="off" spellcheck="false" :placeholder="placeholder" :aria-keyshortcuts="slash ? '/' : undefined">
    <button v-if="text" type="button" class="icon-button size-6" aria-label="Clear" title="Clear" @click="text = ''; input!.focus()"><AppIcon name="close" small /></button>
    <kbd v-else-if="slash" class="key pointer-coarse:hidden" aria-hidden="true">/</kbd>
  </div>
</template>
