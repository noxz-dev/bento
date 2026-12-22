<script setup lang="ts">
/** What a program of a branch printed. It is set apart, so that it cannot pose as Bento. */
defineProps<{ text?: string }>()
</script>

<template>
  <figure v-if="text" class="space-y-1 pt-1">
    <figcaption class="text-xs text-zinc-600 dark:text-zinc-300">The program printed</figcaption>
    <pre class="max-h-60 overflow-auto rounded border border-zinc-300 bg-white p-2 font-mono text-xs wrap-anywhere whitespace-pre-wrap dark:border-zinc-700 dark:bg-zinc-900" tabindex="0" aria-label="Program output">{{ text }}</pre>
  </figure>
</template>
