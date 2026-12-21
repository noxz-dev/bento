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
</script>

<template>
  <ol v-if="steps" class="steps" aria-label="Lifecycle">
    <li v-for="s in steps" :key="s.step" :class="s.mark" :title="does[s.step]" :aria-current="s.mark === 'current' ? 'step' : undefined">
      <svg width="14" height="14" viewBox="0 0 14 14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
        <path v-if="s.mark === 'done'" d="M2.5 7.5l3 3 6-7" />
        <path v-else-if="s.mark === 'failed'" d="M3 3l8 8M11 3l-8 8" stroke-width="2.5" />
        <circle v-else-if="s.mark === 'current'" cx="7" cy="7" r="4" fill="currentColor" />
        <circle v-else cx="7" cy="7" r="4" />
      </svg>
      {{ names[s.step] }}<span class="sr-only">, {{ said[s.mark] }}</span>
    </li>
  </ol>
</template>

<style scoped>
.steps { display: grid; grid-template-columns: repeat(10, minmax(0, 1fr)); gap: 2px; }
li { display: flex; flex-direction: column; gap: 0.3rem; padding-top: 0.45rem; border-top: 3px solid var(--color-cell-base); font-size: var(--text-small); color: var(--color-text-tertiary); }
.done { border-color: var(--color-ok-text); color: var(--color-text-secondary); }
.done svg { color: var(--color-ok-text); }
.current { border-color: var(--color-cell-own); color: var(--color-text-primary); font-weight: 650; }
.failed { border-color: var(--color-bad-text); color: var(--color-bad-text); font-weight: 650; }
@container (max-width: 40rem) { .steps { grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 0.6rem 2px; } }
</style>
