<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type CatalogView, type Descriptor } from '../api.ts'
import { bytes } from '../format.ts'
import { useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'

const catalog = useResource(api.catalog)
const search = ref('')
const engines = { postgres: 'PostgreSQL', mongodb: 'MongoDB', clickhouse: 'ClickHouse', rabbitmq: 'RabbitMQ' }
const stages = { migrate: 'Migrate job', bootstrap: 'Bootstrap job', seed: 'Seed job', 'on-demand': 'Job on demand' }
const kind = (d: Descriptor) => d.scope === 'shared' ? 'Shared service' : d.kind === 'job' ? stages[d.stage ?? 'on-demand'] : d.nginx ? 'Gateway, nginx' : 'Service'
const origins = { branch: 'its branch', main: '.bento folder on main', central: 'Central catalog' }

function needs(d: Descriptor): string[] {
  return [
    ...Object.entries(d.needs.dependencies ?? {}).map(([n, v]) => (v.databases?.length ? `${n} (${v.databases.join(', ')})` : n)),
    ...(d.needs.services ?? []), ...(d.needs.shared ?? []),
  ]
}
const rows = computed(() => {
  const q = search.value.trim().toLowerCase()
  return Object.entries(catalog.data.value?.components ?? {})
    .filter(([n, d]) => [n, d.repository, kind(d), ...needs(d)].join(' ').toLowerCase().includes(q))
    .sort(([a, x], [b, y]) => (x.repository ?? '').localeCompare(y.repository ?? '') || a.localeCompare(b))
})
const access = (d: Descriptor) => [
  ...(d.expose?.public_paths?.length ? [`Public without sign-in: ${d.expose.public_paths.join(', ')}`] : []),
  ...(d.expose?.auth === 'self' ? ['Signs users in by itself'] : []),
  ...(d.egress?.length ? [`Calls ${d.egress.map((e) => (e.port ? `${e.host}:${e.port}` : e.host)).join(', ')}`] : []),
  ...(d.writable_root ? ['Writable root file system'] : []),
  ...(d.capabilities?.length ? [`Capabilities ${d.capabilities.join(', ')}`] : []),
]
const users = (c: CatalogView, dep: string) => Object.entries(c.components).filter(([, d]) => d.needs.dependencies?.[dep]).map(([n]) => n).sort()
</script>

<template>
  <div class="page">
    <div class="page-head"><h1>Catalog</h1><p class="secondary">What an environment is made of, and what a branch can replace.</p></div>
    <LoadState :of="catalog" what="the catalog" :rows="8" v-slot="{ data }">
      <div class="box adapt">
        <section class="cell flush">
          <div class="cell-head">
            <h2>Components</h2>
            <div class="search push"><label for="search" class="sr-only">Search components</label><AppIcon name="search" /><input id="search" v-model="search" type="search" class="input" autocomplete="off" placeholder="Name, repository or database" /></div>
          </div>
          <EmptyState v-if="!Object.keys(data.components).length" title="The catalog is empty">Run <code>bento init</code> to draft it from a Compose file and an nginx config.</EmptyState>
          <EmptyState v-else-if="!rows.length" :title="`Nothing matches “${search}”`">Search looks at names, repositories, kinds and dependencies.<template #action><button type="button" class="btn" @click="search = ''">Clear search</button></template></EmptyState>
          <table v-else class="table folds">
            <caption class="sr-only">Components</caption>
            <thead><tr><th>Component</th><th>Kind</th><th>Repository</th><th>Needs</th><th>Access</th><th class="end">Reserve</th><th class="end">Limit</th><th class="end">CPUs</th></tr></thead>
            <tbody>
              <tr v-for="[name, d] in rows" :key="name">
                <td class="whole"><b>{{ name }}</b><p v-if="d.expose" class="small secondary wrap-any">{{ d.expose.name }}-&lt;name&gt;.{{ data.base_domain }}</p></td>
                <td data-label="Kind">{{ kind(d) }}</td>
                <td data-label="Repository"><span class="wrap-any">{{ d.repository || 'None' }}</span><p v-if="d.origin" class="small secondary">{{ origins[d.origin] }}</p></td>
                <td data-label="Needs" class="wide">{{ needs(d).join(', ') || 'Nothing' }}</td>
                <td data-label="Access" class="wide wrap-any" :class="{ idle: !access(d).length }"><p v-for="a in access(d)" :key="a">{{ a }}</p></td>
                <td data-label="Reserve" class="end num">{{ bytes(data.limits[name]?.reserve_bytes) }}</td>
                <td data-label="Limit" class="end num">{{ bytes(data.limits[name]?.memory_bytes) }}</td>
                <td data-label="CPUs" class="end num">{{ data.limits[name]?.cpus ?? '' }}</td>
              </tr>
            </tbody>
          </table>
        </section>
        <section class="cell flush">
          <div class="cell-head"><h2>Databases and brokers</h2></div>
          <p v-if="!Object.keys(data.dependencies).length" class="pad secondary">The catalog names none.</p>
          <table v-else class="table folds">
            <caption class="sr-only">Databases and brokers</caption>
            <thead><tr><th>Name</th><th>Engine</th><th>Modes</th><th>Server</th><th>Used by</th></tr></thead>
            <tbody>
              <tr v-for="[name, d] in Object.entries(data.dependencies).sort()" :key="name">
                <td class="whole"><b>{{ name }}</b></td>
                <td data-label="Engine">{{ engines[d.engine] ?? d.engine }}<p class="small secondary wrap-any">{{ d.image }}</p></td>
                <td data-label="Modes">{{ d.modes.length ? d.modes.join(' or ') : 'shared' }}</td>
                <td data-label="Server" class="wrap-any">{{ d.server ? d.server.host : 'Managed by Bento' }}</td>
                <td data-label="Used by" class="wide">{{ users(data, name).join(', ') || 'Nothing' }}</td>
              </tr>
            </tbody>
          </table>
        </section>
      </div>
    </LoadState>
  </div>
</template>

<style scoped>
b { font-weight: 650; }
.pad { padding: 0.25rem 1rem 1rem; }
.wide { max-width: 20rem; }
.search { position: relative; width: min(100%, 18rem); }
@media (max-width: 40rem) { .search { width: 100%; } }
.search svg { position: absolute; inset-inline-start: 0.6rem; top: 50%; translate: 0 -50%; color: var(--color-text-secondary); pointer-events: none; }
.search .input { padding-inline-start: 2rem; }
</style>
