<script setup lang="ts">
import { computed } from 'vue'
import type { Status } from '../api.ts'
import { lifecycle, type StepMark } from '../format.ts'

const { env } = defineProps<{ env: Status }>()
const steps = computed(() => lifecycle(env))
const names: Record<string, string> = {
  resolve: 'Resolve', place: 'Place', provision: 'Provision', render: 'Render', migrate: 'Migrate',
  bootstrap: 'Bootstrap', start: 'Start', seed: 'Seed', expose: 'Expose', report: 'Report',
}
const does: Record<string, string> = {
  resolve: 'Finds commits and images', place: 'Reserves memory on a host', provision: 'Creates databases and credentials',
  render: 'Builds the hardened project', migrate: 'Runs the migrations', bootstrap: 'Creates the first data',
  start: 'Starts services and checks health', seed: 'Loads the seed set', expose: 'Opens the addresses', report: 'Posts to the pull requests',
}
const said: Record<StepMark, string> = { done: 'done', current: 'in progress', failed: 'stopped here', waiting: 'not started' }
const text: Record<StepMark, string> = {
  done: 'text-zinc-600 dark:text-zinc-300', current: 'font-medium', failed: 'font-medium text-bad-ink', waiting: 'quiet',
}
const bar: Record<StepMark, string> = { done: 'bg-ok', current: 'bg-info', failed: 'bg-bad', waiting: 'bg-zinc-200 dark:bg-zinc-700' }
const mark: Record<StepMark, string> = { done: 'text-ok', current: 'text-info', failed: 'text-bad', waiting: '' }
</script>

<template>
  <ol v-if="steps" class="steps grid grid-cols-10 gap-1" aria-label="Lifecycle">
    <li v-for="s in steps" :key="s.step" class="min-w-0 text-xs" :class="text[s.mark]" :title="does[s.step]" :aria-current="s.mark === 'current' ? 'step' : undefined">
      <span class="mb-1.5 block h-1 rounded-full" :class="bar[s.mark]" />
      <span class="flex items-center gap-1">
        <svg class="size-3 shrink-0" :class="mark[s.mark]" viewBox="0 0 14 14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path v-if="s.mark === 'done'" d="M2.5 7.5l3 3 6-7" />
          <path v-else-if="s.mark === 'failed'" d="M3 3l8 8M11 3l-8 8" stroke-width="2.5" />
          <circle v-else-if="s.mark === 'current'" cx="7" cy="7" r="4" fill="currentColor" />
          <circle v-else cx="7" cy="7" r="4" />
        </svg>
        <span class="truncate">{{ names[s.step] }}</span><span class="sr-only">, {{ said[s.mark] }}</span>
      </span>
    </li>
  </ol>
</template>

<style scoped>
@container (max-width: 50rem) { .steps { grid-template-columns: repeat(5, minmax(0, 1fr)); row-gap: 0.75rem; } }
@container (max-width: 26rem) { .steps { grid-template-columns: repeat(4, minmax(0, 1fr)); } }
</style>
