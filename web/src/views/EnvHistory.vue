<script setup lang="ts">
import { computed, onUnmounted } from 'vue'
import { api, type Revision } from '../api.ts'
import { act } from '../actions.ts'
import { blocked } from '../access.ts'
import { useEnv } from '../env.ts'
import { actor, ago, exact, revisionChanges } from '../format.ts'
import { listen } from '../live.ts'
import { me } from '../session.ts'
import { now, useDebounced, useResource } from '../ui.ts'
import EmptyState from '../components/EmptyState.vue'
import EventRow from '../components/EventRow.vue'
import LoadState from '../components/LoadState.vue'

const { env, refresh } = useEnv()
const revisions = useResource(() => api.revisions(env.value.name), { key: () => env.value.id })
const events = useResource(() => api.audit({ env: env.value.name, limit: 100 }), { key: () => env.value.id })
const reread = useDebounced(() => { void revisions.refresh(); void events.refresh() }, 300)
onUnmounted(listen({ event: (ev) => { if (ev.env === env.value.id) reread() }, resync: reread }))

const why = computed(() => blocked('rollback', env.value, me.value.identity))
const changes = (all: Revision[], i: number) => revisionChanges(all[i]!, all[i + 1])
</script>

<template>
  <div class="box history">
    <section class="cell flush">
      <div class="cell-head"><h2>Revisions</h2><p v-if="why" class="secondary">Rolling back: {{ why }}</p></div>
      <LoadState :of="revisions" what="revisions" inset v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No revisions">Every change of this environment becomes a revision.</EmptyState>
        <ol>
          <li v-for="(r, i) in data" :key="r.revision" class="revision">
            <div class="number num">{{ r.revision }}</div>
            <div class="stack tight">
              <p class="wrap-any"><b>{{ r.cause.intent }}</b> <span v-if="r.revision === env.applied_revision" class="tag ok">Last ready</span> <span v-if="r.revision === env.revision && r.revision !== env.applied_revision" class="tag">Newest</span></p>
              <p class="small secondary">{{ actor(r.cause.actor).id }}, <span :title="exact(r.created_at)">{{ ago(r.created_at, now) }}</span></p>
              <ul v-if="changes(data, i).length" class="changes">
                <li v-for="c in changes(data, i)" :key="c.what"><b>{{ c.what }}</b> <code v-if="c.from">{{ c.from }}</code><template v-if="c.from && c.to"> to </template><code v-if="c.to">{{ c.to }}</code> <span class="secondary wrap-any">{{ c.detail }}</span></li>
              </ul>
              <p v-else-if="i === data.length - 1" class="small secondary">{{ Object.values(r.components).filter((c) => c.override).length }} of {{ Object.keys(r.components).length }} components run a branch</p>
            </div>
            <button v-if="!why && i > 0" type="button" class="btn" @click="act('rollback', env, { revision: r.revision, after: refresh })">Roll back<span class="sr-only"> to revision {{ r.revision }}</span></button>
          </li>
        </ol>
      </LoadState>
    </section>
    <section class="cell flush">
      <div class="cell-head"><h2>Timeline</h2></div>
      <LoadState :of="events" what="the timeline" inset v-slot="{ data }">
        <EmptyState v-if="!data.length" title="Nothing has happened yet">State changes, jobs and actions appear here.</EmptyState>
        <ol><EventRow v-for="e in data" :key="e.seq" :event="e" /></ol>
        <p v-if="data.length === 100" class="more"><RouterLink :to="{ path: '/audit', query: { env: env.name } }">Older entries in the audit log</RouterLink></p>
      </LoadState>
    </section>
  </div>
</template>

<style scoped>
.history { grid-template-columns: repeat(auto-fit, minmax(min(100%, 27rem), 1fr)); }
.revision { display: grid; grid-template-columns: 2rem minmax(0, 1fr) auto; gap: 0.5rem; align-items: start; padding: 0.6rem 1rem; border-top: 1px solid var(--color-separator); }
.revision:first-child { border-top: 0; }
.number { font-weight: 650; }
.changes { display: grid; gap: 0.15rem; font-size: var(--text-small); }
b { font-weight: 650; }
.more { padding: 0.75rem 1rem; border-top: 1px solid var(--color-separator); }
</style>
