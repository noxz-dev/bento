<script setup lang="ts">
import { computed } from 'vue'

/** Each kind of state has its own shape, so it reads without colour. The label is always beside it, or read out alone where the same marks stand below each other. A past state is a record, so it never turns. */
const props = defineProps<{ state: string; label?: string; past?: boolean; bare?: boolean }>()

const looks: Record<string, [shape: string, tone: string]> = {
  ready: ['solid', 'text-ok'], healthy: ['solid', 'text-ok'], succeeded: ['tick', 'text-ok'],
  degraded: ['triangle', 'text-warn'], unhealthy: ['triangle', 'text-warn'], restarting: ['triangle', 'text-warn'],
  failed: ['cross', 'text-bad'], exited: ['cross', 'text-bad'], timeout: ['cross', 'text-bad'],
  stopped: ['bars', 'text-zinc-500'], asleep: ['bars', 'text-zinc-500'], destroyed: ['bars', 'text-zinc-500'],
  pending: ['dotted', 'text-zinc-500'], requested: ['dotted', 'text-info'], waiting_image: ['dotted', 'text-info'],
  destroying: ['turning', 'text-zinc-500'],
  cancelled: ['bars', 'text-zinc-500'],
  // Of tests.
  passed: ['tick', 'text-ok'], broken: ['cross', 'text-bad'], flaky: ['triangle', 'text-warn'], already_broken: ['ring', 'text-zinc-500'],
  could_not_run: ['triangle', 'text-bad'], waiting: ['dotted', 'text-info'], skipped: ['bars', 'text-zinc-500'],
}
const names: Record<string, string> = { waiting_image: 'Waiting for image', timeout: 'Timed out', already_broken: 'Already broken on main', could_not_run: 'Could not run' }
const look = computed(() => {
  const now = looks[props.state] ?? ['turning', 'text-info']
  return props.past && now[0] === 'turning' ? ['ring', 'text-zinc-500'] : now
})
const text = computed(() => props.label ?? names[props.state] ?? props.state[0]?.toUpperCase() + props.state.slice(1))
</script>

<template>
  <span class="inline-flex items-center gap-1.5 font-medium whitespace-nowrap">
    <svg class="size-3 shrink-0" :class="[look[1], { turning: look[0] === 'turning' }]" viewBox="0 0 14 14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <circle v-if="look[0] === 'solid'" cx="7" cy="7" r="4.5" fill="currentColor" stroke="none" />
      <path v-else-if="look[0] === 'tick'" d="M2 7.5l3.5 3.5L12 3.5" />
      <path v-else-if="look[0] === 'triangle'" d="M7 1.5L13 12.5H1z" fill="currentColor" stroke="currentColor" stroke-width="1" />
      <path v-else-if="look[0] === 'cross'" d="M2.5 2.5l9 9M11.5 2.5l-9 9" stroke-width="2.5" />
      <path v-else-if="look[0] === 'bars'" d="M4.5 3v8M9.5 3v8" stroke-width="2.5" />
      <circle v-else-if="look[0] === 'dotted'" cx="7" cy="7" r="5" stroke-dasharray=".1 3.93" />
      <circle v-else-if="look[0] === 'ring'" cx="7" cy="7" r="4.5" />
      <template v-else><circle cx="7" cy="7" r="5" opacity=".3" /><path d="M7 2a5 5 0 0 1 5 5" /></template>
    </svg>
    <span :class="bare && 'sr-only'">{{ text }}</span>
  </span>
</template>

<style scoped>
@media (prefers-reduced-motion: no-preference) {
  .turning { animation: turn 1.4s linear infinite; }
  @keyframes turn { to { rotate: 1turn; } }
}
</style>
