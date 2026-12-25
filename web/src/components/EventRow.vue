<script setup lang="ts">
import { computed } from 'vue'
import type { BentoEvent } from '../api.ts'
import { actor, ago, exact } from '../format.ts'
import { now } from '../ui.ts'
import StateMark from './StateMark.vue'
const { event } = defineProps<{ event: BentoEvent; showEnv?: boolean }>()
/** Unless the message already begins with it. */
const revision = computed(() => (event.revision && !event.message.startsWith(`Revision ${event.revision}`) ? `Revision ${event.revision}` : ''))
</script>

<template>
  <li class="event hover:bg-zinc-50 dark:hover:bg-zinc-800/60">
    <time class="quiet text-xs leading-5 whitespace-nowrap tabular-nums" :datetime="event.at" :title="exact(event.at)">{{ ago(event.at, now) }}</time>
    <RouterLink v-if="showEnv && event.env_name" class="env focus-ring truncate rounded font-medium hover:underline" :to="{ path: '/audit', query: { env: event.env_name } }">{{ event.env_name }}</RouterLink>
    <span v-else-if="showEnv" class="env quiet">Installation</span>
    <div class="what min-w-0">
      <p class="wrap-anywhere">{{ event.message }}</p>
      <p v-if="event.type === 'state' && event.state || revision || event.reason" class="quiet mt-0.5 flex flex-wrap items-center gap-x-3 text-xs">
        <StateMark v-if="event.type === 'state' && event.state" :state="event.state" past />
        <span v-if="revision">{{ revision }}</span>
        <code v-if="event.reason" class="code">{{ event.reason }}</code>
      </p>
    </div>
    <span class="who quiet truncate text-xs leading-5" :title="event.actor">{{ actor(event.actor).id }}</span>
  </li>
</template>

<style scoped>
.event { display: grid; grid-template-columns: 6rem minmax(0, 1fr) minmax(0, 13rem); gap: 0 1rem; padding: calc(var(--spacing) * 2) calc(var(--spacing) * 3.5); }
.event:has(.env) { grid-template-columns: 6rem minmax(0, 14rem) minmax(0, 1fr) minmax(0, 13rem); }
@container (max-width: 46rem) {
  .event, .event:has(.env) { grid-template-columns: 6rem minmax(0, 1fr); }
  .what { grid-column: 2; }
  .who { grid-column: 2; }
}
</style>
