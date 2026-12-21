<script setup lang="ts">
import type { BentoEvent } from '../api.ts'
import { actor, ago, exact } from '../format.ts'
import { now } from '../ui.ts'
import StateMark from './StateMark.vue'
defineProps<{ event: BentoEvent; showEnv?: boolean }>()
</script>

<template>
  <li class="event">
    <time class="num secondary" :datetime="event.at" :title="exact(event.at)">{{ ago(event.at, now) }}</time>
    <div class="wrap-any">
      <p>
        <RouterLink v-if="showEnv && event.env_name" class="strong" :to="{ path: '/audit', query: { env: event.env_name } }">{{ event.env_name }}</RouterLink>
        {{ event.message }}
      </p>
      <p class="small secondary">
        <StateMark v-if="event.type === 'state' && event.state" :state="event.state" />
        {{ actor(event.actor).id }}<template v-if="event.revision">, revision {{ event.revision }}</template><template v-if="event.reason">, <code>{{ event.reason }}</code></template>
      </p>
    </div>
  </li>
</template>

<style scoped>
.event { display: grid; grid-template-columns: 6rem minmax(0, 1fr); gap: 0.5rem; padding: 0.5rem 1rem; border-top: 1px solid var(--color-separator); }
.event:first-child { border-top: 0; }
.small :deep(.state) { margin-inline-end: 0.5rem; }
</style>
