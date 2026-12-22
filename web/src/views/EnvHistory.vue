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
import AppPanel from '../components/AppPanel.vue'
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
  <div class="grid items-start gap-5 xl:grid-cols-2">
    <AppPanel title="Revisions" :hint="why && `Rolling back: ${why}`">
      <LoadState :of="revisions" what="revisions" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="No revisions">Every change of this environment becomes a revision.</EmptyState>
        <ol class="divided text-ui">
          <li v-for="(r, i) in data" :key="r.revision" class="grid grid-cols-[1.75rem_minmax(0,1fr)_auto] items-start gap-2 py-2 pr-2.5 pl-3.5">
            <span class="quiet tabular-nums">{{ r.revision }}</span>
            <div class="min-w-0">
              <p class="wrap-anywhere"><span class="font-medium">{{ r.cause.intent }}</span> <span v-if="r.revision === env.applied_revision" class="tag bg-ok-tint text-ok-ink dark:bg-ok-tint dark:text-ok-ink">Last ready</span> <span v-if="r.revision === env.revision && r.revision !== env.applied_revision" class="tag">Newest</span></p>
              <p class="hint">{{ actor(r.cause.actor).id }}, <span :title="exact(r.created_at)">{{ ago(r.created_at, now) }}</span></p>
              <ul v-if="changes(data, i).length" class="mt-1 text-xs">
                <li v-for="c in changes(data, i)" :key="c.what" class="wrap-anywhere"><span class="font-medium">{{ c.what }}</span> <code v-if="c.from" class="code">{{ c.from }}</code><template v-if="c.from && c.to"> to </template><code v-if="c.to" class="code">{{ c.to }}</code> <span class="quiet">{{ c.detail }}</span></li>
              </ul>
              <p v-else-if="i === data.length - 1" class="hint">{{ Object.values(r.components).filter((c) => c.override).length }} of {{ Object.keys(r.components).length }} components run a branch</p>
            </div>
            <button v-if="!why && i > 0" type="button" class="outline-button" @click="act('rollback', env, { revision: r.revision, after: refresh })">Roll back<span class="sr-only"> to revision {{ r.revision }}</span></button>
          </li>
        </ol>
      </LoadState>
    </AppPanel>
    <AppPanel title="Timeline">
      <LoadState :of="events" what="the timeline" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="Nothing has happened yet">State changes, jobs and actions appear here.</EmptyState>
        <ol class="divided text-ui"><EventRow v-for="e in data" :key="e.seq" :event="e" /></ol>
        <p v-if="data.length === 100" class="border-t border-zinc-200 px-3.5 py-2.5 text-ui dark:border-zinc-700/70"><RouterLink class="link" :to="{ path: '/audit', query: { env: env.name } }">Older entries in the audit log</RouterLink></p>
      </LoadState>
    </AppPanel>
  </div>
</template>
