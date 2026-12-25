<script setup lang="ts">
import { onUnmounted } from 'vue'
import { api, type CapacityView, type ComponentUse, type HostView, type Summary } from '../api.ts'
import { age, ago, bytes, exact, person, sizing, time } from '../format.ts'
import { listen } from '../live.ts'
import { noAdmin } from '../session.ts'
import { notify, notifyError, now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import EventRow from '../components/EventRow.vue'
import HostMemory from '../components/HostMemory.vue'
import LoadState from '../components/LoadState.vue'
import StateMark from '../components/StateMark.vue'

const view = useResource<{ capacity: CapacityView; environments: Summary[] }>(async () => {
  const [capacity, environments] = await Promise.all([api.capacity(), api.environments()])
  return { capacity, environments }
}, { every: () => 10_000 })
const reread = useDebounced(() => void view.refresh(), 500)
onUnmounted(listen({ event: (ev) => { if (ev.type === 'state' || ev.type === 'admin' || ev.type === 'move') reread() }, resync: reread }))

const running = (envs: Summary[]) => envs.filter((e) => e.reserved_bytes > 0).length
/** The alert rule of the server uses the same half hour. */
const oldSnapshot = (t: string | undefined) => now.value - (time(t) ?? 0) > 30 * 60_000
const lowDisk = (h: HostView) => h.disk_free < h.disk_total * 0.15

function drain(h: HostView) {
  if (h.draining) {
    void api.drainHost(h.id, false).then(() => { notify(`${h.id} takes environments again.`); reread() }, notifyError)
    return
  }
  openDialog(ConfirmDialog, {
    title: `Drain ${h.id}?`, verb: `Drain ${h.id}`, done: `Draining ${h.id}.`, after: reread,
    text: h.environments.length === 1
      ? 'Its environment moves to another host and is briefly unavailable. Without room elsewhere it waits in the queue. No new ones are placed here.'
      : h.environments.length
      ? `Its ${h.environments.length} environments move to other hosts one by one, and each is briefly unavailable. Without room elsewhere they wait in the queue. No new ones are placed here.`
      : 'No environments are placed here until you take it back.',
    work: () => api.drainHost(h.id, true),
  })
}
const remove = (h: HostView) => openDialog(ConfirmDialog, {
  title: `Remove ${h.id}?`, verb: `Remove ${h.id}`, danger: true, done: `Removed ${h.id}.`, after: reread,
  text: 'Its runner can no longer connect. To use the host again, join it with a new token.',
  work: () => api.removeHost(h.id),
})
const uses = (c: CapacityView) => Object.entries(c.components).sort(([a, x], [b, y]) => y.used_max_bytes - x.used_max_bytes || a.localeCompare(b))
const widest = (c: CapacityView) => Math.max(1, ...Object.values(c.components).map((u) => Math.max(u.memory_bytes, u.used_max_bytes)))
const counted = (u: ComponentUse) => (u.counts_learned && u.learned_bytes) || u.reserve_bytes
const marks = { warn: 'alert', info: 'info', ok: 'check', none: undefined } as const
</script>

<template>
  <div class="page">
    <h1 class="page-title">Capacity</h1>
    <LoadState :of="view" what="capacity" v-slot="{ data: { capacity: c, environments } }">
      <p class="flex flex-wrap gap-x-7 gap-y-1 px-1 text-ui">
        <span><b class="tabular-nums">{{ running(environments) }}</b><template v-if="c.max_environments"> of <b class="tabular-nums">{{ c.max_environments }}</b></template> <span class="quiet">environments running</span></span>
        <span><b class="tabular-nums">{{ c.queue.length }}</b> <span class="quiet">in the queue</span></span>
        <span :class="oldSnapshot(c.last_snapshot) && 'flex items-center gap-1.5 text-warn-ink'"><AppIcon v-if="oldSnapshot(c.last_snapshot)" name="alert" small /><span :class="!oldSnapshot(c.last_snapshot) && 'quiet'">Last snapshot <b class="font-medium tabular-nums" :title="exact(c.last_snapshot)">{{ ago(c.last_snapshot, now) }}</b><template v-if="oldSnapshot(c.last_snapshot)">. It should be younger than 30 minutes</template></span></span>
      </p>

      <AppPanel title="Hosts" :hint="c.hosts.length ? 'The upright line is what environments may reserve. Memory behind it is kept for the system and the shared servers.' : undefined">
        <template v-if="noAdmin" #actions><span class="hint">Admins can drain hosts here.</span></template>
        <EmptyState v-if="!c.hosts.length" title="No host is connected">Run <code class="code">bento runner join</code> on a server with Docker. Create its token under <RouterLink class="link" to="/settings/tokens">Settings, Tokens</RouterLink>.</EmptyState>
        <div class="divided">
          <article v-for="h in c.hosts" :key="h.id" class="space-y-3 p-3.5" :aria-label="h.id">
            <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-ui">
              <h3 class="font-medium">{{ h.id }}</h3>
              <span v-if="h.platform" class="tag" title="Runs Bento and the shared servers">Platform server</span>
              <StateMark v-if="!h.connected" state="failed" label="Not connected" />
              <StateMark v-else-if="h.draining" state="starting" label="Draining" />
              <StateMark v-else-if="h.hot_since" state="degraded" :label="`Busy for ${age(now - (time(h.hot_since) ?? now))}`" />
              <StateMark v-else state="ready" label="Connected" />
              <span class="hint">Heartbeat <span :title="exact(h.last_heartbeat)">{{ ago(h.last_heartbeat, now) }}</span>, bento {{ h.version }}, Docker {{ h.docker_version }}</span>
              <span class="hint inline-flex items-center gap-1" :class="lowDisk(h) && 'font-medium text-warn-ink'"><AppIcon v-if="lowDisk(h)" name="alert" small />{{ bytes(h.disk_free) }} of {{ bytes(h.disk_total) }} disk free</span>
              <span v-if="!noAdmin" class="ml-auto flex gap-1.5">
                <span v-if="h.draining && h.connected && !h.environments.length" class="hint self-center">Stop its runner to remove it.</span>
                <button v-if="!h.connected && !h.environments.length" type="button" class="outline-button" @click="remove(h)">Remove<span class="sr-only"> {{ h.id }}</span></button>
                <button type="button" class="outline-button" @click="drain(h)">{{ h.draining ? 'Take back' : 'Drain' }}<span class="sr-only"> {{ h.id }}</span></button>
              </span>
            </div>
            <HostMemory :host="h" :environments="environments" />
          </article>
        </div>
      </AppPanel>

      <AppPanel v-if="c.hosts.length > 1 || c.moves.length" title="Moves between hosts" :hint="c.balances ? 'When a host stays short of memory or CPU, Bento moves an environment away, first those that nobody uses. Those with their own database server only move when somebody asks.' : 'Bento moves nothing by itself, because balance is off in the server’s config file.'">
        <p v-if="!c.moves.length" class="hint px-3.5 py-3">Nothing has moved lately.</p>
        <ul v-else class="divided text-ui"><EventRow v-for="m in c.moves" :key="m.seq" :event="m" show-env /></ul>
      </AppPanel>

      <AppPanel title="Queue">
        <p v-if="!c.queue.length" class="hint px-3.5 py-3">Empty. New environments start at once.</p>
        <table v-else class="table folds">
          <caption class="sr-only">Environments waiting for memory</caption>
          <thead><tr><th>Position</th><th>Environment</th><th>Created by</th><th class="end">Waiting</th></tr></thead>
          <tbody><tr v-for="(e, i) in c.queue" :key="e.id">
            <td data-label="Position" class="tabular-nums">{{ i + 1 }}</td>
            <td data-label="Environment"><RouterLink class="focus-ring rounded font-medium hover:underline" :to="`/environments/${e.name}`">{{ e.name }}</RouterLink></td>
            <td data-label="Created by">{{ person(e.creator) }}</td>
            <td data-label="Waiting" class="end tabular-nums">{{ age(now - (time(e.problem?.since ?? e.created_at) ?? now)) }}</td>
          </tr></tbody>
        </table>
      </AppPanel>

      <AppPanel title="Memory per component" hint="Over all running containers. Placement counts the reserve from the server’s config file, or what was learned from the last 7 days where the last column says so.">
        <EmptyState v-if="!uses(c).length" title="No containers yet">Measured use appears once an environment runs.</EmptyState>
        <table v-else class="table folds [--fold:5rem]">
          <caption class="sr-only">Memory per component</caption>
          <thead><tr><th>Component</th><th class="end">Containers</th><th class="end">Reserve</th><th class="end">Learned</th><th class="end">Average</th><th class="end">Highest</th><th class="end">Limit</th><th class="bar w-1/4">Highest use against reserve and limit</th><th>Size</th></tr></thead>
          <tbody>
            <tr v-for="[name, u] in uses(c)" :key="name">
              <td class="whole font-medium">{{ name }}</td>
              <td data-label="Containers" class="end tabular-nums">{{ u.containers }}</td>
              <td data-label="Reserve" class="end tabular-nums" :class="u.counts_learned && 'quiet'">{{ bytes(u.reserve_bytes) }}</td>
              <td data-label="Learned" class="end tabular-nums" :class="{ none: !u.learned_bytes, quiet: !u.counts_learned }">{{ u.learned_bytes ? bytes(u.learned_bytes) : '' }}</td>
              <td data-label="Average" class="end tabular-nums">{{ u.containers ? bytes(u.used_avg_bytes) : '' }}</td>
              <td data-label="Highest" class="end tabular-nums">{{ u.containers ? bytes(u.used_max_bytes) : '' }}</td>
              <td data-label="Limit" class="end tabular-nums">{{ bytes(u.memory_bytes) }}</td>
              <td class="bar whole"><div class="relative mt-1 h-3" aria-hidden="true">
                <i class="absolute top-0.5 left-0 h-2 rounded-full border border-zinc-300 dark:border-zinc-600" :style="{ width: `${(100 * u.memory_bytes) / widest(c)}%` }" /><i class="absolute top-0.5 left-0 h-2 rounded-full" :class="sizing(u).level === 'warn' ? 'bg-warn' : 'bg-zinc-400 dark:bg-zinc-500'" :style="{ width: `${(100 * u.used_max_bytes) / widest(c)}%` }" /><i class="absolute top-0 h-3 w-0.5 rounded-full bg-zinc-800 dark:bg-zinc-100" :style="{ insetInlineStart: `${(100 * counted(u)) / widest(c)}%` }" />
              </div></td>
              <td data-label="Size"><span class="inline-flex items-center gap-1.5 whitespace-nowrap" :class="sizing(u).level === 'warn' ? 'font-medium text-warn-ink' : 'quiet'"><AppIcon v-if="marks[sizing(u).level]" :name="marks[sizing(u).level]!" small />{{ sizing(u).text }}</span></td>
            </tr>
          </tbody>
        </table>
      </AppPanel>

      <AppPanel title="Shared servers and services">
        <p v-if="!Object.keys(c.shared).length" class="hint px-3.5 py-3">The catalog names none.</p>
        <table v-else class="table folds">
          <caption class="sr-only">Shared servers and services</caption>
          <thead><tr><th>Name</th><th>State</th><th>Message</th><th class="end">Checked</th></tr></thead>
          <tbody><tr v-for="[name, s] in Object.entries(c.shared).sort(([, a], [, b]) => Number(a.ok) - Number(b.ok))" :key="name">
            <td class="whole font-medium">{{ name }}</td>
            <td data-label="State"><StateMark :state="s.ok ? 'healthy' : 'failed'" :label="s.ok ? 'Healthy' : 'Failing'" /></td>
            <td data-label="Message" class="wrap-anywhere" :class="{ none: !s.message }">{{ s.message }}</td>
            <td data-label="Checked" class="end whitespace-nowrap tabular-nums" :title="exact(s.at)">{{ ago(s.at, now) }}</td>
          </tr></tbody>
        </table>
      </AppPanel>
    </LoadState>
  </div>
</template>

<style scoped>
b { font-weight: 600; }
@container (min-width: 46rem) and (max-width: 58rem) { .bar { display: none; } }
</style>
