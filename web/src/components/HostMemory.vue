<script setup lang="ts">
import { computed } from 'vue'
import type { HostView, Summary } from '../api.ts'
import { bytes } from '../format.ts'

/** Reserved, used and limit on one scale, so the lines for capacity and total cut through all three. CPU has a scale of its own. */
const { host, environments } = defineProps<{ host: HostView; environments: Summary[] }>()
const scale = computed(() => Math.max(host.memory_total, host.limit_bytes, host.reserved_bytes, 1))
const cpu = computed(() => Math.min(1, host.cpu_used ?? 0))
const pct = (n: number) => `${(100 * n) / scale.value}%`
const parts = computed(() => {
  const known = environments.filter((e) => e.host === host.id && e.reserved_bytes).sort((a, b) => b.reserved_bytes - a.reserved_bytes)
  const rest = host.reserved_bytes - known.reduce((n, e) => n + e.reserved_bytes, 0)
  return { known, rest: Math.max(0, rest) }
})
</script>

<template>
  <div class="memory grid grid-cols-[4.5rem_minmax(0,1fr)_9.5rem] items-center gap-x-4 gap-y-2 text-xs">
    <span class="quiet">Reserved</span>
    <div class="track h-7">
      <i class="lane" :style="{ width: pct(host.memory_total) }" />
      <div class="absolute inset-0 flex">
        <RouterLink v-for="e in parts.known" :key="e.id" :to="`/environments/${e.name}`" class="part focus-ring focus-visible:ring-inset hover:bg-accent-300 dark:hover:bg-accent-800" :style="{ width: pct(e.reserved_bytes) }" :title="`${e.name}, ${bytes(e.reserved_bytes)}`">
          <span aria-hidden="true" class="truncate">{{ e.name }}</span><span class="sr-only">{{ e.name }} reserves {{ bytes(e.reserved_bytes) }}</span>
        </RouterLink>
        <span v-if="parts.rest" class="part bg-zinc-300 dark:bg-zinc-600" :style="{ width: pct(parts.rest) }" title="Other" />
      </div>
      <i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" />
    </div>
    <span class="value tabular-nums">{{ bytes(host.reserved_bytes) }} <span class="quiet">of {{ bytes(host.capacity_bytes) }}</span></span>

    <p v-if="parts.known.length" class="names quiet" aria-hidden="true">{{ parts.known.map((e) => e.name).join(', ') }}</p>

    <span class="quiet">Used now</span>
    <div class="track h-3"><i class="lane" :style="{ width: pct(host.memory_total) }" /><i class="relative h-1.5 rounded-full" :class="host.memory_used > host.memory_total * 0.9 ? 'bg-warn' : 'bg-zinc-400 dark:bg-zinc-500'" :style="{ width: pct(host.memory_used) }" /><i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" /></div>
    <span class="value tabular-nums">{{ bytes(host.memory_used) }} <span class="quiet">of {{ bytes(host.memory_total) }}</span></span>

    <template v-if="host.cpus">
      <span class="quiet">CPU now</span>
      <div class="track h-3"><i class="lane w-full" /><i class="relative h-1.5 rounded-full" :class="cpu > 0.9 ? 'bg-warn' : 'bg-zinc-400 dark:bg-zinc-500'" :style="{ width: `${100 * cpu}%` }" /></div>
      <span class="value tabular-nums">{{ Math.round(100 * cpu) }} % <span class="quiet">of {{ host.cpus }} CPUs</span></span>
    </template>

    <span class="quiet">Limits</span>
    <div class="track h-3"><i class="lane" :style="{ width: pct(host.memory_total) }" /><i v-if="host.limit_bytes" class="relative h-1.5 rounded-full border border-zinc-400 dark:border-zinc-500" :style="{ width: pct(host.limit_bytes) }" /><i class="mark" :style="{ insetInlineStart: pct(host.capacity_bytes) }" /></div>
    <span class="value tabular-nums">{{ bytes(host.limit_bytes) }} <span class="quiet">{{ host.capacity_bytes && host.limit_bytes ? `${(host.limit_bytes / host.capacity_bytes).toFixed(1)}× capacity` : '' }}</span></span>
  </div>
</template>

<style scoped>
@reference '../style.css';
.track { @apply relative flex items-center; }
.lane { @apply absolute inset-y-0 left-0 rounded-md bg-zinc-100 dark:bg-zinc-800; }
.part { @apply relative flex min-w-1 items-center overflow-hidden rounded-md border-r-2 border-white bg-accent-200 bg-clip-padding px-2 text-tiny font-medium whitespace-nowrap text-accent-950 transition-colors duration-150 dark:border-zinc-900 dark:bg-accent-900 dark:text-accent-100; }
.mark { @apply absolute -inset-y-0.5 -ml-px w-0.5 rounded-full bg-zinc-800 dark:bg-zinc-100; }
.names { display: none; }
@container (max-width: 40rem) {
  .memory { grid-template-columns: 1fr max-content; grid-auto-flow: dense; @apply gap-y-1; }
  .track { grid-column: 1 / -1; @apply mb-1.5; }
  .value { grid-column: 2; justify-self: end; }
  /* The blocks are too narrow for names here, so the names follow in the same order. */
  .part > .truncate { visibility: hidden; }
  .names { display: block; grid-column: 1 / -1; @apply mb-1.5; }
}
</style>
