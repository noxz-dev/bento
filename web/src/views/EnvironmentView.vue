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
        <RouterLink to="/environments" class="btn primary">Show environments</RouterLink>
        <RouterLink :to="{ path: '/audit', query: { env: props.env } }" class="btn">Read its audit log</RouterLink>
      </template>
    </EmptyState>
    <template v-else>
      <RouterLink to="/environments" class="back plain secondary"><AppIcon name="back" :size="14" />Environments</RouterLink>
      <EmptyState v-if="!status.data.value && status.error.value?.reason === 'not_found'" :title="`There is no environment named ${props.env}`">
        It may have been destroyed, or the name is spelled differently.
        <template #action>
          <RouterLink to="/environments" class="btn primary">Show environments</RouterLink>
          <RouterLink :to="{ path: '/audit', query: { env: props.env } }" class="btn">Search the audit log</RouterLink>
        </template>
      </EmptyState>
      <LoadState v-else :of="status" what="the environment" :rows="8">
        <div class="page-head">
          <h1>{{ env.name }}</h1>
          <span role="status"><StateMark :state="env.state" /></span>
          <span class="secondary small">ID <code>{{ env.id }}</code></span>
          <div class="row push">
            <button v-if="env.state === 'stopped' && !why('start')" type="button" class="btn primary" @click="run('start')"><AppIcon name="play" />Start</button>
            <a v-for="([expose, url], i) in open ? urls : []" :key="expose" :href="url" target="_blank" rel="noopener" class="btn" :class="{ primary: i === 0 }">Open {{ expose }}<AppIcon name="external" :size="14" /><span class="sr-only">, in a new tab</span></a>
            <button v-if="!changeBlocked && catalogView" type="button" class="btn" @click="change">Change overrides</button>
            <MenuButton v-if="env.role !== 'reader'" label="Actions" :items="menu" />
          </div>
        </div>
        <p v-if="env.role === 'reader'" class="secondary">You can read this environment. Only its owners and members can change it.</p>
        <p v-else-if="changeBlocked && env.state !== 'destroying'" class="secondary">{{ changeBlocked }}</p>
        <nav class="segments tabs" aria-label="Environment">
          <RouterLink v-for="t in tabs" :key="t.name" :to="{ name: t.name, params: { env: env.name } }" :aria-current="$route.name === t.name ? 'page' : undefined">{{ t.label }}</RouterLink>
        </nav>
        <RouterView />
      </LoadState>
    </template>
  </div>
</template>

<style scoped>
.back { display: inline-flex; align-items: center; gap: 0.25rem; justify-self: start; min-height: 1.5rem; margin-bottom: -0.75rem; }
.tabs { justify-self: start; }
@media (max-width: 40rem) { .page-head .push { margin-inline-start: 0; } }
</style>
