<script setup lang="ts">
import { computed, onUnmounted } from 'vue'
import { api, type CapacityView, type HostView, type Summary } from '../api.ts'
import { adminOnly } from '../access.ts'
import { age, ago, bytes, exact, person, sizing, time } from '../format.ts'
import { listen } from '../live.ts'
import { me } from '../session.ts'
import { notify, notifyError, now, openDialog, useDebounced, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import HostMemory from '../components/HostMemory.vue'
import LoadState from '../components/LoadState.vue'
import StateMark from '../components/StateMark.vue'

const view = useResource<{ capacity: CapacityView; environments: Summary[] }>(async () => {
  const [capacity, environments] = await Promise.all([api.capacity(), api.environments()])
  return { capacity, environments }
}, { every: () => 10_000 })
const reread = useDebounced(() => void view.refresh(), 500)
onUnmounted(listen({ event: (ev) => { if (ev.type === 'state' || ev.type === 'admin') reread() }, resync: reread }))

const noAdmin = computed(() => adminOnly(me.value.identity))
const running = (envs: Summary[]) => envs.filter((e) => e.reserved_bytes > 0).length
/** The alert rule of the server uses the same half hour. */
const oldSnapshot = (t: string | undefined) => now.value - (time(t) ?? 0) > 30 * 60_000

function drain(h: HostView) {
  if (h.draining) {
    void api.drainHost(h.id, false).then(() => { notify(`${h.id} takes environments again.`); reread() }, notifyError)
    return
  }
  openDialog(ConfirmDialog, {
    title: `Drain ${h.id}?`, verb: `Drain ${h.id}`, done: `Draining ${h.id}.`, after: reread,
    text: h.environments.length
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
const marks = { warn: 'alert', info: 'info', ok: 'check', none: undefined } as const
</script>

<template>
  <div class="page">
    <h1>Capacity</h1>
    <LoadState :of="view" what="capacity" :rows="8" v-slot="{ data: { capacity: c, environments } }">
      <p class="facts-line">
        <span><b class="num">{{ running(environments) }}</b><template v-if="c.max_environments"> of <b class="num">{{ c.max_environments }}</b></template> environments running</span>
        <span><b class="num">{{ c.queue.length }}</b> in the queue</span>
        <span :class="{ warn: oldSnapshot(c.last_snapshot) }"><AppIcon v-if="oldSnapshot(c.last_snapshot)" name="alert" /> Last snapshot <b class="num" :title="exact(c.last_snapshot)">{{ ago(c.last_snapshot, now) }}</b><template v-if="oldSnapshot(c.last_snapshot)">. It should be younger than 30 minutes</template></span>
      </p>

      <p v-if="c.hosts.length" class="hint">The upright line on each host is what environments may reserve. Memory behind it is kept for the system, and on the server of Bento for the shared servers.</p>
      <div class="box adapt">
        <section v-if="!c.hosts.length" class="cell flush">
          <EmptyState title="No host is connected">Run <code>bento runner join</code> on a server with Docker. Create its token under Settings.</EmptyState>
        </section>
        <section v-for="h in c.hosts" :key="h.id" class="cell">
          <div class="cell-head">
            <h2>{{ h.id }}</h2>
            <StateMark v-if="!h.connected" state="failed" label="Not connected" />
            <StateMark v-else-if="h.draining" state="starting" label="Draining" />
            <StateMark v-else state="ready" label="Connected" />
            <span class="secondary small">Heartbeat <span :title="exact(h.last_heartbeat)">{{ ago(h.last_heartbeat, now) }}</span>, runner {{ h.version }}, Docker {{ h.docker_version }}</span>
            <span class="small" :class="h.disk_free < h.disk_total * 0.15 ? 'warn strong' : 'secondary'">{{ bytes(h.disk_free) }} of {{ bytes(h.disk_total) }} disk free</span>
            <span v-if="!noAdmin" class="row push">
              <button v-if="(h.draining || !h.connected) && !h.environments.length" type="button" class="btn" @click="remove(h)">Remove</button>
              <button type="button" class="btn" @click="drain(h)">{{ h.draining ? 'Take back' : 'Drain' }}<span class="sr-only"> {{ h.id }}</span></button>
            </span>
          </div>
          <HostMemory :host="h" :environments="environments" />
        </section>

        <section class="cell flush">
          <div class="cell-head"><h2>Queue</h2></div>
          <p v-if="!c.queue.length" class="pad secondary">Empty. New environments start at once.</p>
          <table v-else class="table folds">
            <caption class="sr-only">Environments waiting for memory</caption>
            <thead><tr><th>Position</th><th>Environment</th><th>Owner</th><th>Waiting</th></tr></thead>
            <tbody><tr v-for="(e, i) in c.queue" :key="e.id">
              <td data-label="Position" class="num">{{ i + 1 }}</td>
              <td data-label="Environment"><RouterLink :to="`/environments/${e.name}`">{{ e.name }}</RouterLink></td>
              <td data-label="Owner">{{ person(e.owner) }}</td>
              <td data-label="Waiting" class="num">{{ age(now - (time(e.problem?.since ?? e.created_at) ?? now)) }}</td>
            </tr></tbody>
          </table>
        </section>

        <section class="cell flush">
          <div class="cell-head"><h2>Memory per component</h2><p class="secondary">Over all running containers. Limits are set in the server’s config file.</p></div>
          <EmptyState v-if="!uses(c).length" title="No containers yet">Measured use appears once an environment runs.</EmptyState>
          <table v-else class="table folds">
            <caption class="sr-only">Memory per component</caption>
            <thead><tr><th>Component</th><th class="end">Containers</th><th class="end">Reserve</th><th class="end">Average</th><th class="end">Highest</th><th class="end">Limit</th><th class="bar-col">Highest use against reserve and limit</th><th>Size</th></tr></thead>
            <tbody>
              <tr v-for="[name, u] in uses(c)" :key="name">
                <td class="whole"><b>{{ name }}</b></td>
                <td data-label="Containers" class="end num">{{ u.containers }}</td>
                <td data-label="Reserve" class="end num">{{ bytes(u.reserve_bytes) }}</td>
                <td data-label="Average" class="end num">{{ u.containers ? bytes(u.used_avg_bytes) : '' }}</td>
                <td data-label="Highest" class="end num">{{ u.containers ? bytes(u.used_max_bytes) : '' }}</td>
                <td data-label="Limit" class="end num">{{ bytes(u.memory_bytes) }}</td>
                <td class="whole bar-col"><div class="bar" aria-hidden="true">
                  <i class="limit" :style="{ width: `${(100 * u.memory_bytes) / widest(c)}%` }" /><i class="used" :class="{ high: sizing(u).level === 'warn' }" :style="{ width: `${(100 * u.used_max_bytes) / widest(c)}%` }" /><i class="reserve" :style="{ insetInlineStart: `${(100 * u.reserve_bytes) / widest(c)}%` }" />
                </div></td>
                <td data-label="Size"><span class="size" :class="[sizing(u).level === 'warn' ? 'warn strong' : 'secondary']"><AppIcon v-if="marks[sizing(u).level]" :name="marks[sizing(u).level]!" :size="14" />{{ sizing(u).text }}</span></td>
              </tr>
            </tbody>
          </table>
        </section>

        <section class="cell flush">
          <div class="cell-head"><h2>Shared servers and services</h2></div>
          <p v-if="!Object.keys(c.shared).length" class="pad secondary">The catalog names none.</p>
          <table v-else class="table folds">
            <caption class="sr-only">Shared servers and services</caption>
            <thead><tr><th>Name</th><th>State</th><th>Message</th><th class="end">Checked</th></tr></thead>
            <tbody><tr v-for="[name, s] in Object.entries(c.shared).sort()" :key="name">
              <td class="whole"><b>{{ name }}</b></td>
              <td data-label="State"><StateMark :state="s.ok ? 'healthy' : 'failed'" :label="s.ok ? 'Healthy' : 'Failing'" /></td>
              <td data-label="Message" class="wrap-any" :class="{ idle: !s.message }">{{ s.message }}</td>
              <td data-label="Checked" class="end num" :title="exact(s.at)">{{ ago(s.at, now) }}</td>
            </tr></tbody>
          </table>
        </section>
      </div>
      <p v-if="noAdmin" class="hint">Admins can drain hosts here.</p>
    </LoadState>
  </div>
</template>

<style scoped>
.facts-line { display: flex; flex-wrap: wrap; gap: 0.25rem 2rem; }
.facts-line svg { vertical-align: -0.15em; }
b { font-weight: 650; }
.pad { padding: 0.25rem 1rem 1rem; }
.bar-col { width: 24%; }
.folds { --fold: 5.5rem; }
.bar { position: relative; height: 0.9rem; margin-top: 0.2rem; }
.bar i { position: absolute; inset-inline-start: 0; top: 0.2rem; height: 0.5rem; border-radius: 3px; }
.limit { border: 1.5px solid var(--color-border); }
.used { background: var(--color-border-strong); }
.used.high { background: var(--color-warn-text); }
.bar .reserve { top: 0; width: 2px; height: 0.9rem; border-radius: 0; background: var(--color-text-primary); }
.size { display: inline-flex; align-items: center; gap: 0.3rem; }
</style>
