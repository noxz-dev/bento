<script setup lang="ts" generic="T extends string | number">
import { useId } from 'vue'

/** A choice among a few, side by side. */
defineProps<{ label: string; choices: readonly { value: T; label: string; note?: string }[] }>()
const chosen = defineModel<T>({ required: true })
const name = useId()
</script>

<template>
  <div role="radiogroup" :aria-label="label" class="inline-flex max-w-full flex-wrap rounded-lg bg-zinc-100 p-0.5 dark:bg-zinc-950/50">
    <label v-for="c in choices" :key="c.value" class="relative">
      <input v-model="chosen" type="radio" :name="name" :value="c.value" class="peer sr-only">
      <span class="inline-flex h-7 cursor-pointer items-center gap-1.5 rounded-md px-2 text-xs whitespace-nowrap text-zinc-600 transition-colors duration-150 peer-checked:bg-white peer-checked:font-medium peer-checked:text-zinc-900 peer-checked:shadow-sm peer-focus-visible:ring-2 peer-focus-visible:ring-accent-600 hover:text-zinc-900 dark:text-zinc-400 dark:peer-checked:bg-zinc-700 dark:peer-checked:text-zinc-100 dark:peer-focus-visible:ring-accent-400/70 dark:hover:text-zinc-100 pointer-coarse:h-9">{{ c.label }}<span v-if="c.note" class="font-normal tabular-nums">{{ c.note }}</span></span>
    </label>
  </div>
</template>
