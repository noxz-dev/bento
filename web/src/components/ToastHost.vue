<script setup lang="ts">
import { dismiss, toasts } from '../ui.ts'
import AppIcon from './AppIcon.vue'
</script>

<template>
  <div class="toasts" role="status">
    <div v-for="t in toasts" :key="t.id" class="toast">
      <AppIcon :name="t.kind === 'ok' ? 'check' : 'alert'" :class="t.kind" />
      <div class="wrap-any"><p :class="{ strong: t.hint }">{{ t.text }}</p><p v-if="t.hint" class="secondary">{{ t.hint }}</p></div>
      <button type="button" class="btn quiet icon" aria-label="Dismiss" @click="dismiss(t.id)"><AppIcon name="close" /></button>
    </div>
  </div>
</template>

<style scoped>
.toasts { position: fixed; z-index: 4; inset: auto 1rem 1rem auto; display: grid; gap: 0.5rem; width: min(24rem, 100vw - 2rem); pointer-events: none; }
.toast { display: flex; align-items: center; gap: 0.6rem; padding: 0.35rem 0.4rem 0.35rem 0.8rem; border-radius: 10px; background: var(--color-bg-raised); box-shadow: var(--shadow-raised); pointer-events: auto; }
.toast > div { flex: 1; }
@media (max-width: 50rem) { .toasts { bottom: calc(4.25rem + env(safe-area-inset-bottom)); } }
@media (prefers-reduced-motion: no-preference) {
  .toast { animation: in 160ms cubic-bezier(0.2, 0, 0, 1); }
  @keyframes in { from { opacity: 0; translate: 0 8px; } }
}
</style>
