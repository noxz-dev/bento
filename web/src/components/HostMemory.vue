<script setup lang="ts">
import { computed } from 'vue'
import type { HostView, Summary } from '../api.ts'
import { bytes } from '../format.ts'

/** Reserved, used and limit on one scale, so the lines for capacity and total cut through all three. */
const { host, environments } = defineProps<{ host: HostView; environments: Summary[] }>()
const scale = computed(() => Math.max(host.memory_total, host.limit_bytes, host.reserved_bytes, 1))
const pct = (n: number) => `${(100 * n) / scale.value}%`
const parts = computed(() => {
  const known = environments.filter((e) => e.host === host.id && e.reserved_bytes).sort((a, b) => b.reserved_bytes - a.reserved_bytes)
  const rest = host.reserved_bytes - known.reduce((n, e) => n + e.reserved_bytes, 0)
  return { known, rest: Math.max(0, rest) }
})
</script>

<template>
  <div class="memory">
    <span class="key">Reserved</span>
    <div class="track"><i class="lane" :style="{ width: pct(host.memory_total) }" />
      <div class="tray">
        <RouterLink v-for="e in parts.known" :key="e.id" :to="`/environments/${e.name}`" class="part plain" :style="{ width: pct(e.reserved_bytes) }" :title="`${e.name}, ${bytes(e.reserved_bytes)}`">
          <span aria-hidden="true" class="clip">{{ e.name }}</span><span class="sr-only">{{ e.name }} reserves {{ bytes(e.reserved_bytes) }}</span>
        </RouterLink>
        <span v-if="parts.rest" class="part" :style="{ width: pct(parts.rest) }" title="Other" />
      </div>
      <i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" />
    </div>
    <span class="value num">{{ bytes(host.reserved_bytes) }} <span class="secondary">of {{ bytes(host.capacity_bytes) }}</span></span>

    <p v-if="parts.known.length" class="names" aria-hidden="true">{{ parts.known.map((e) => e.name).join(', ') }}</p>

    <span class="key">Used now</span>
    <div class="track thin"><i class="lane" :style="{ width: pct(host.memory_total) }" /><i class="fill" :class="{ high: host.memory_used > host.memory_total * 0.9 }" :style="{ width: pct(host.memory_used) }" /><i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" /></div>
    <span class="value num">{{ bytes(host.memory_used) }} <span class="secondary">of {{ bytes(host.memory_total) }}</span></span>

    <span class="key">Limits</span>
    <div class="track thin"><i class="lane" :style="{ width: pct(host.memory_total) }" /><i v-if="host.limit_bytes" class="outline" :style="{ width: pct(host.limit_bytes) }" /><i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" /></div>
    <span class="value num">{{ bytes(host.limit_bytes) }} <span class="secondary">{{ host.capacity_bytes && host.limit_bytes ? `${(host.limit_bytes / host.capacity_bytes).toFixed(1)}× capacity` : '' }}</span></span>
  </div>
</template>

<style scoped>
.memory { display: grid; grid-template-columns: 4.5rem minmax(0, 1fr) 9.5rem; align-items: center; gap: 0.45rem 0.9rem; }
.names { display: none; color: var(--color-text-secondary); font-size: var(--text-small); }
.key { color: var(--color-text-secondary); font-size: var(--text-small); }
.track { position: relative; height: 2rem; display: flex; align-items: center; }
.track.thin { height: 0.9rem; }
.lane { position: absolute; inset: 0 auto 0 0; border-radius: 5px; background: var(--color-bg-page); }
.tray { position: absolute; inset: 0; display: flex; padding: 3px 0; }
.part {
  position: relative; display: flex; align-items: center; min-width: 4px; padding-inline: 0.4rem; overflow: hidden;
  border-radius: 4px; border-inline-end: 2px solid var(--color-bg-surface); background: var(--color-cell-own); background-clip: padding-box;
  color: var(--color-text-on-solid); font-size: var(--text-tiny); font-weight: 600; white-space: nowrap;
}
.part:focus-visible { outline-offset: -3px; outline-color: var(--color-text-on-solid); }
@media (hover: hover) { a.part:hover { text-decoration: underline; } }
.fill { position: relative; height: 0.5rem; border-radius: 3px; background: var(--color-border-strong); }
.fill.high { background: var(--color-warn-text); }
.outline { position: relative; height: 0.5rem; border-radius: 3px; border: 1.5px solid var(--color-border-strong); }
.mark { position: absolute; top: -0.25rem; bottom: -0.25rem; width: 2px; margin-inline-start: -1px; background: var(--color-text-primary); }
@media (max-width: 40rem) {
  .memory { grid-template-columns: 1fr max-content; gap: 0.2rem 1rem; }
  .track { grid-row: auto; grid-column: 1 / -1; order: 0; }
  .value { grid-column: 2; }
  .key { grid-column: 1; }
  .track { margin-bottom: 0.4rem; }
  /* The compartments are too narrow for names here, so the names follow in the same order. */
  .part .clip { visibility: hidden; }
  .names { display: block; grid-column: 1 / -1; margin-bottom: 0.4rem; }
  .memory { grid-auto-flow: dense; }
}
</style>
