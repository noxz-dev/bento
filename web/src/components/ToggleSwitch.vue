<script setup lang="ts">
const on = defineModel<boolean>({ required: true })
defineProps<{ disabled?: boolean }>()
</script>

<template>
  <button
    type="button"
    role="switch"
    :aria-checked="on"
    :disabled="disabled"
    class="focus-ring inline-flex min-h-6 items-center gap-1.5 rounded text-left text-xs text-zinc-500 transition-colors hover:text-zinc-700 disabled:opacity-50 dark:text-zinc-400 dark:hover:text-zinc-200 pointer-coarse:min-h-10"
    @click="on = !on"
  >
    <span class="relative h-3.5 w-6 shrink-0 rounded-full transition-colors" :class="on ? 'bg-accent-600' : 'bg-zinc-400 dark:bg-zinc-600'" aria-hidden="true">
      <span class="absolute top-0.5 left-0.5 size-2.5 rounded-full bg-white shadow-sm transition-transform" :class="on && 'translate-x-2.5'" />
    </span>
    <slot />
  </button>
</template>
