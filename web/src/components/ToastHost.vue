<script setup lang="ts">
import { dismiss, toasts } from '../ui.ts'
import AppIcon from './AppIcon.vue'
</script>

<template>
  <div class="pointer-events-none fixed inset-x-4 bottom-[calc(4.5rem+env(safe-area-inset-bottom))] z-40 ml-auto grid max-w-sm gap-2 md:bottom-4" role="status">
    <div v-for="t in toasts" :key="t.id" class="fades float pointer-events-auto flex items-start gap-2.5 py-1.5 pr-1.5 pl-3.5 text-ui">
      <AppIcon :name="t.kind === 'ok' ? 'check' : 'alert'" class="mt-1.5" :class="t.kind === 'ok' ? 'text-ok' : 'text-bad'" />
      <div class="min-w-0 flex-1 py-1 wrap-anywhere"><p :class="t.hint && 'font-medium'">{{ t.text }}</p><p v-if="t.hint" class="hint">{{ t.hint }}</p></div>
      <button type="button" class="icon-button size-7" aria-label="Dismiss" @click="dismiss(t.id)"><AppIcon name="close" small /></button>
    </div>
  </div>
</template>
