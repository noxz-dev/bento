<script setup lang="ts">
import { computed } from 'vue'

/** Each state has its own shape, so it reads without colour. The label is always beside it. */
const props = defineProps<{ state: string; label?: string }>()

const looks: Record<string, [shape: string, tone: string]> = {
  ready: ['solid', 'ok'], healthy: ['solid', 'ok'], succeeded: ['tick', 'ok'],
  degraded: ['triangle', 'warn'], unhealthy: ['triangle', 'warn'], restarting: ['triangle', 'warn'], timeout: ['cross', 'bad'],
  failed: ['cross', 'bad'], exited: ['cross', 'bad'],
  stopped: ['bars', 'secondary'], destroyed: ['bars', 'tertiary'],
  pending: ['dotted', 'tertiary'], requested: ['dotted', 'secondary'], waiting_image: ['dotted', 'secondary'],
}
const names: Record<string, string> = {
  waiting_image: 'Waiting for image', timeout: 'Timed out',
}
const look = computed(() => looks[props.state] ?? ['turning', 'secondary'])
const text = computed(() => props.label ?? names[props.state] ?? props.state[0]?.toUpperCase() + props.state.slice(1))
</script>

<template>
  <span class="state">
    <svg :class="look" width="14" height="14" viewBox="0 0 14 14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <circle v-if="look[0] === 'solid'" cx="7" cy="7" r="5" fill="currentColor" stroke="none" />
      <path v-else-if="look[0] === 'tick'" d="M2 7.5l3.5 3.5L12 3.5" />
      <path v-else-if="look[0] === 'triangle'" d="M7 1L13.5 13H.5z" fill="currentColor" stroke="none" />
      <path v-else-if="look[0] === 'cross'" d="M2.5 2.5l9 9M11.5 2.5l-9 9" stroke-width="2.5" />
      <path v-else-if="look[0] === 'bars'" d="M4 3v8M10 3v8" stroke-width="2.5" />
      <circle v-else-if="look[0] === 'dotted'" cx="7" cy="7" r="5" stroke-dasharray=".1 3.93" />
      <template v-else><circle cx="7" cy="7" r="5" opacity=".3" /><path d="M7 2a5 5 0 0 1 5 5" /></template>
    </svg>
    <span>{{ text }}</span>
  </span>
</template>

<style scoped>
.state { display: inline-flex; align-items: baseline; gap: 0.4rem; font-weight: 600; white-space: nowrap; }
svg { translate: 0 0.12em; }
@media (prefers-reduced-motion: no-preference) {
  .turning { animation: turn 1.4s linear infinite; }
  @keyframes turn { to { rotate: 1turn; } }
}
</style>
