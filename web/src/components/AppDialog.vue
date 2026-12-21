<script setup lang="ts">
import { onBeforeUnmount, onMounted, useId, useTemplateRef } from 'vue'
import { closeDialog } from '../ui.ts'
import AppIcon from './AppIcon.vue'

defineProps<{ title: string; wide?: boolean }>()
const el = useTemplateRef('el')
const id = useId()
// close() before the element leaves the page gives focus back to what opened it.
onMounted(() => el.value!.showModal())
onBeforeUnmount(() => el.value!.close())
</script>

<template>
  <dialog ref="el" :class="{ wide }" :aria-labelledby="id" @cancel.prevent="closeDialog">
    <header>
      <h2 :id="id" tabindex="-1" autofocus>{{ title }}</h2>
      <button type="button" class="btn quiet icon" aria-label="Close" @click="closeDialog"><AppIcon name="close" /></button>
    </header>
    <div class="body"><slot /></div>
    <footer v-if="$slots.footer"><slot name="footer" /></footer>
  </dialog>
</template>

<style scoped>
dialog {
  width: min(34rem, 100vw - 1.5rem); max-width: none; max-height: min(46rem, 100dvh - 1.5rem);
  padding: 0; border: 0; border-radius: 12px;
  background: var(--color-bg-raised); color: inherit; box-shadow: var(--shadow-raised);
  overflow: hidden; overscroll-behavior: contain;
}
dialog[open] { display: flex; flex-direction: column; }
dialog.wide { width: min(46rem, 100vw - 1.5rem); }
dialog::backdrop { background: var(--color-bg-scrim); }
header { display: flex; align-items: start; gap: 1rem; padding: 0.9rem 0.75rem 0.5rem 1.25rem; }
header h2 { flex: 1; outline: none; padding-top: 0.3rem; font-size: 1.125rem; text-wrap: balance; overflow-wrap: anywhere; }
.body { display: grid; gap: 1rem; padding: 0.25rem 1.25rem 1.25rem; overflow: auto; overscroll-behavior: contain; grid-template-columns: minmax(0, 1fr); }
footer { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 0.75rem; padding: 0.75rem 1.25rem; border-top: 1px solid var(--color-separator); }
@media (prefers-reduced-motion: no-preference) {
  dialog[open] { animation: rise 160ms cubic-bezier(0.2, 0, 0, 1); }
  @keyframes rise { from { opacity: 0; translate: 0 8px; } }
}
</style>
