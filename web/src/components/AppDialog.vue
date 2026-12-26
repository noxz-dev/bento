<script setup lang="ts">
import { onBeforeUnmount, onMounted, useId, useTemplateRef } from 'vue'
import { closeDialog } from '../ui.ts'

/** `huge` is for pictures: as wide as the window, up to a limit. */
defineProps<{ title: string; wide?: boolean; huge?: boolean }>()
const el = useTemplateRef('el')
const id = useId()
// close() before the element leaves the page gives focus back to what opened it.
onMounted(() => el.value!.showModal())
onBeforeUnmount(() => el.value!.close())
</script>

<template>
  <dialog
    ref="el" :aria-labelledby="id"
    class="fades m-auto max-h-[calc(100dvh-2rem)] w-[calc(100%-2rem)] flex-col overflow-hidden overscroll-contain rounded-2xl bg-white text-zinc-900 shadow-xl backdrop:bg-zinc-950/40 open:flex dark:bg-zinc-800 dark:text-zinc-100"
    :class="huge ? 'max-w-[90rem]' : wide ? 'max-w-2xl' : 'max-w-md'"
    @cancel.prevent="closeDialog"
  >
    <h2 :id="id" tabindex="-1" autofocus class="shrink-0 px-5 pt-5 pb-2 text-base font-semibold text-balance wrap-anywhere outline-none">{{ title }}</h2>
    <div class="min-h-0 flex-1 space-y-4 overflow-y-auto overscroll-contain px-5 pt-1 pb-5 text-sm"><slot /></div>
    <footer class="flex shrink-0 flex-wrap justify-end gap-2 border-t border-zinc-200/80 px-5 py-3 dark:border-zinc-700/70"><slot name="footer"><button type="button" class="outline-button-large" @click="closeDialog">Close</button></slot></footer>
  </dialog>
</template>
