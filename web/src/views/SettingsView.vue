<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { adminOnly } from '../access.ts'
import { me } from '../session.ts'

const noAdmin = computed(() => adminOnly(me.value.identity))
const tabs = [
  { to: '/settings', label: 'General' }, { to: '/settings/people', label: 'People', admin: true }, { to: '/settings/tokens', label: 'Tokens' },
  { to: '/settings/secrets', label: 'Secrets', admin: true }, { to: '/settings/network', label: 'Outbound calls' }, { to: '/settings/system', label: 'System', admin: true },
]
const route = useRoute()
const refused = computed(() => noAdmin.value && tabs.some((t) => t.admin && t.to === route.path))
</script>

<template>
  <div class="page max-w-5xl">
    <div class="space-y-3">
      <h1 class="page-title">Settings</h1>
      <nav class="-mx-1 flex gap-0.5 overflow-x-auto border-b [scrollbar-width:none] border-zinc-200 px-1 pb-0.5 dark:border-zinc-700/70" aria-label="Settings">
        <RouterLink v-for="t in tabs.filter((t) => !t.admin || !noAdmin)" :key="t.to" :to="t.to" class="tab" :aria-current="$route.path === t.to ? 'page' : undefined">{{ t.label }}</RouterLink>
      </nav>
    </div>
    <p v-if="refused" class="hint">{{ noAdmin }}</p>
    <RouterView v-else v-slot="{ Component }"><component :is="Component" /></RouterView>
  </div>
</template>
