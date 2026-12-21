<script setup lang="ts" generic="T">
import type { Resource } from '../ui.ts'
import { now } from '../ui.ts'
import { age, sentence } from '../format.ts'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'

/** Loading, failed and out-of-date, the same way in every view. */
defineProps<{ of: Resource<T>; what: string; rows?: number; inset?: boolean }>()
defineSlots<{ default(p: { data: T }): unknown }>()
</script>

<template>
  <div v-if="of.data.value === undefined && of.error.value" :class="{ inset }"><ErrorNotice :error="of.error.value" :retry="of.refresh" /></div>
  <div v-else-if="of.data.value === undefined" class="wait" :class="{ inset }" role="status">
    <span class="sr-only">Loading {{ what }}</span>
    <i v-for="n in rows ?? 5" :key="n" :style="{ width: `${[92, 74, 84, 61, 79][n % 5]}%` }" />
  </div>
  <template v-else>
    <p v-if="of.error.value" class="stale notice warn" role="status">
      <AppIcon name="alert" />
      <span>{{ sentence(of.error.value.message) }}. This is from {{ age(now - of.at.value) === 'now' ? 'less than a minute' : age(now - of.at.value) }} ago.</span>
    </p>
    <slot :data="of.data.value as T" />
  </template>
</template>

<style scoped>
.wait { display: grid; gap: 0.9rem; padding-block: 0.6rem; }
.inset { padding: 1rem; }
.wait i { height: 0.75rem; border-radius: 4px; background: var(--color-separator); }
.stale { margin: 3px; }
@media (prefers-reduced-motion: no-preference) {
  .wait i { animation: wait 1.6s ease-in-out infinite alternate; }
  @keyframes wait { to { opacity: 0.45; } }
}
</style>
