<script setup lang="ts">
import { useCopy } from '../ui.ts'
import AppIcon from './AppIcon.vue'

/** Copies a text that is shown elsewhere. `otherwise` says what to do where the browser does not allow it. */
const { text, otherwise } = defineProps<{ text: string; otherwise?: string }>()
const { said, copied, copy } = useCopy(otherwise)
</script>

<template>
  <span class="inline-flex flex-wrap items-center gap-x-1.5">
    <button type="button" class="quiet-button" @click="copy(text)"><span class="swap" :class="copied && 'text-accent-700 dark:text-accent-400'" :data-on="copied || undefined"><AppIcon name="copy" small /><AppIcon name="check" small /></span><slot /></button>
    <span role="status" :class="said && !copied ? 'hint' : 'sr-only'">{{ said }}</span>
  </span>
</template>
