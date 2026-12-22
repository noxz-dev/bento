<script setup lang="ts">
import { computed, onUnmounted, provide, ref } from 'vue'
import { api, type BentoEvent } from '../api.ts'
import { act } from '../actions.ts'
import { blocked, httpUrl, isInProgress, mayOverride, type EnvAction } from '../access.ts'
import { currentEnv } from '../env.ts'
import { applyToStatus, listen } from '../live.ts'
import { me } from '../session.ts'
import { openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import ChangeDialog from '../components/ChangeDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import MenuButton, { type MenuItem } from '../components/MenuButton.vue'
import StateMark from '../components/StateMark.vue'

const props = defineProps<{ env: string }>()
const catalog = useResource(api.catalog)
const gone = ref(false)

let during: BentoEvent[] = []
const status = useResource(async () => {
  during = []
  const read = await api.environment(props.env)
  gone.value = false
  return during.reduce(applyToStatus, read)
}, {
  key: () => props.env,
  // Container health, memory and restarts change without an event.
  every: (s) => (gone.value ? 0 : s && isInProgress(s.state) ? 5000 : 20_000),
})
const reread = useDebounced(() => { if (!gone.value) void status.refresh() }, 300)
onUnmounted(listen({
  event(ev) {
    during.push(ev)
    const current = status.data.value
    if (!current || ev.env !== current.id) return
    status.data.value = applyToStatus(current, ev)
    if (ev.state === 'destroyed') gone.value = true
    else reread()
  },
  resync: reread,
}))

const env = computed(() => status.data.value!)
const catalogView = computed(() => catalog.data.value)
provide(currentEnv, { env, catalog: catalogView, refresh: reread })

const who = computed(() => me.value.identity)
const why = (a: EnvAction) => blocked(a, env.value, who.value)
const run = (a: EnvAction) => act(a, env.value, { after: reread })

const changeBlocked = computed(() => {
  const reason = why('change')
  if (reason || env.value.role === 'owner' || !catalogView.value) return reason
  const any = Object.keys(catalogView.value.components).some((c) => mayOverride(c, env.value, who.value, catalogView.value))
  return any ? undefined : 'Members change only their own components.'
})
const change = () => openDialog(ChangeDialog, { env: env.value, catalog: catalogView.value, after: reread })

const menu = computed<MenuItem[]>(() => [
  { label: 'Stop', icon: 'stop', blocked: why('stop'), run: () => run('stop') },
  { label: 'Redeploy all', icon: 'refresh', blocked: why('redeploy'), run: () => run('redeploy') },
  { label: 'Refresh baseline', icon: 'download', blocked: why('refresh'), run: () => run('refresh') },
  { label: 'Extend lifetime', icon: 'history', blocked: why('extend'), run: () => run('extend') },
  { label: 'Change owners', icon: 'user', blocked: why('owners'), run: () => run('owners') },
  { label: 'Reset data', icon: 'alert', danger: true, blocked: why('reset-data'), run: () => run('reset-data') },
  { label: 'Destroy', icon: 'trash', danger: true, blocked: why('destroy'), run: () => run('destroy') },
])
const urls = computed(() => Object.entries(env.value.urls).filter(([, u]) => httpUrl(u)))
const open = computed(() => env.value.state === 'ready' || env.value.state === 'degraded')
const tabs = [
  { name: 'overview', label: 'Overview' }, { name: 'logs', label: 'Logs' },
  { name: 'jobs', label: 'Jobs' }, { name: 'history', label: 'History' },
]
</script>

<template>
  <div class="page">
    <EmptyState v-if="gone" :title="`${props.env} is destroyed`">
      Its containers, databases and addresses are gone. What happened to it stays in the audit log.
      <template #action>
        <RouterLink to="/environments" class="main-button">Show environments</RouterLink>
        <RouterLink :to="{ path: '/audit', query: { env: props.env } }" class="outline-button-large">Read its audit log</RouterLink>
      </template>
    </EmptyState>
    <EmptyState v-else-if="!status.data.value && status.error.value?.reason === 'not_found'" :title="`There is no environment named ${props.env}`">
      It may have been destroyed, or the name is spelled differently.
      <template #action>
        <RouterLink to="/environments" class="main-button">Show environments</RouterLink>
        <RouterLink :to="{ path: '/audit', query: { env: props.env } }" class="outline-button-large">Search the audit log</RouterLink>
      </template>
    </EmptyState>
    <LoadState v-else :of="status" what="the environment">
      <div class="space-y-3">
        <div class="flex flex-wrap items-center gap-x-3 gap-y-2.5">
          <div class="-ml-2 flex min-w-0 items-center gap-1">
            <RouterLink to="/environments" class="icon-button size-8" aria-label="All environments" title="All environments"><AppIcon name="back" /></RouterLink>
            <h1 class="page-title">{{ env.name }}</h1>
          </div>
          <span role="status" class="text-ui"><StateMark :state="env.state" /></span>
          <span class="hint">ID <code class="code select-all">{{ env.id }}</code></span>
          <div class="flex flex-wrap items-center gap-1.5 sm:ml-auto">
            <a v-for="([expose, url], i) in open ? urls : []" :key="expose" :href="url" target="_blank" rel="noopener" :class="i === 0 ? 'main-button-small' : 'outline-button'">Open {{ expose }}<AppIcon name="external" small /><span class="sr-only">, in a new tab</span></a>
            <button v-if="env.state === 'stopped' && !why('start')" type="button" class="main-button-small" @click="run('start')"><AppIcon name="play" small />Start</button>
            <button v-if="!changeBlocked && catalogView" type="button" class="outline-button" @click="change">Change overrides</button>
            <MenuButton v-if="env.role !== 'reader'" label="Actions" :items="menu" />
          </div>
        </div>
        <p v-if="env.role === 'reader'" class="hint">You can read this environment. Only its owners and members can change it.</p>
        <p v-else-if="changeBlocked && env.state !== 'destroying'" class="hint">{{ changeBlocked }}</p>
        <nav class="flex gap-0.5 border-b border-zinc-200 dark:border-zinc-700/70" aria-label="Environment">
          <RouterLink v-for="t in tabs" :key="t.name" :to="{ name: t.name, params: { env: env.name } }" class="tab" :aria-current="$route.name === t.name ? 'page' : undefined">{{ t.label }}</RouterLink>
        </nav>
      </div>
      <RouterView />
    </LoadState>
  </div>
</template>

<style scoped>
@reference '../style.css';
/* The bar that marks the current entry of an outline, lying down. */
.tab {
  @apply focus-ring quiet relative flex h-8 items-center rounded-md px-2.5 text-ui transition-colors duration-150 hover:text-zinc-800 dark:hover:text-zinc-200 pointer-coarse:h-10;
}
.tab[aria-current] { @apply font-medium text-zinc-900 dark:text-zinc-50; }
.tab[aria-current]::after {
  content: '';
  @apply absolute inset-x-2 -bottom-0.5 h-[3px] rounded-full bg-accent-500 dark:bg-accent-400;
}
</style>
