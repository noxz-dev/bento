<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type CatalogView, type Descriptor } from '../api.ts'
import { bytes } from '../format.ts'
import { useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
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
    <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1"><h1 class="page-title">Catalog</h1><p class="hint">What an environment is made of, and what a branch can replace.</p><a class="link ml-auto text-xs" :href="api.schemaUrl" target="_blank" rel="noopener">JSON schema of descriptors</a></div>
    <LoadState :of="catalog" what="the catalog" v-slot="{ data }">
      <AppPanel title="Components" :hint="search ? `${rows.length} of ${Object.keys(data.components).length}` : String(Object.keys(data.components).length || '')">
        <template v-if="Object.keys(data.components).length" #actions>
          <div class="search-box w-64 max-sm:w-52">
            <AppIcon name="search" small />
            <input v-model="search" type="search" aria-label="Search components" autocomplete="off" spellcheck="false" placeholder="Search components">
            <button v-if="search" type="button" class="icon-button size-6" aria-label="Clear" title="Clear" @click="search = ''"><AppIcon name="close" small /></button>
          </div>
        </template>
        <EmptyState v-if="!Object.keys(data.components).length" title="The catalog is empty">Run <code class="code">bento init</code> to draft it from a Compose file and an nginx config.</EmptyState>
        <EmptyState v-else-if="!rows.length" :title="`Nothing matches “${search}”`">Search looks at names, repositories, kinds and dependencies.<template #action><button type="button" class="outline-button" @click="search = ''">Clear search</button></template></EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Components</caption>
          <thead><tr><th>Component</th><th>Kind</th><th>Repository</th><th>Needs</th><th>Access</th><th class="end">Reserve</th><th class="end">Limit</th><th class="end">CPUs</th></tr></thead>
          <tbody>
            <tr v-for="[name, d] in rows" :key="name">
              <td class="whole"><span class="font-medium">{{ name }}</span><p v-if="d.expose" class="hint wrap-anywhere">{{ d.expose.name }}-&lt;name&gt;.{{ data.base_domain }}</p></td>
              <td data-label="Kind">{{ kind(d) }}</td>
              <td data-label="Repository"><span class="wrap-anywhere">{{ d.repository || 'None' }}</span><p v-if="d.origin" class="hint">{{ origins[d.origin] }}</p></td>
              <td data-label="Needs" class="whole max-w-80">{{ needs(d).join(', ') || 'Nothing' }}</td>
              <td data-label="Access" class="whole max-w-80 wrap-anywhere" :class="{ none: !access(d).length }"><p v-for="a in access(d)" :key="a">{{ a }}</p></td>
              <td data-label="Reserve" class="end whitespace-nowrap tabular-nums">{{ bytes(data.limits[name]?.reserve_bytes) }}</td>
              <td data-label="Limit" class="end whitespace-nowrap tabular-nums">{{ bytes(data.limits[name]?.memory_bytes) }}</td>
              <td data-label="CPUs" class="end tabular-nums">{{ data.limits[name]?.cpus ?? '' }}</td>
            </tr>
          </tbody>
        </table>
      </AppPanel>
      <AppPanel title="Databases and brokers">
        <p v-if="!Object.keys(data.dependencies).length" class="hint px-3.5 py-3">The catalog names none.</p>
        <table v-else class="table folds">
          <caption class="sr-only">Databases and brokers</caption>
          <thead><tr><th>Name</th><th>Engine</th><th>Modes</th><th>Server</th><th>Used by</th></tr></thead>
          <tbody>
            <tr v-for="[name, d] in Object.entries(data.dependencies).sort()" :key="name">
              <td class="whole font-medium">{{ name }}</td>
              <td data-label="Engine">{{ engines[d.engine] ?? d.engine }}<p class="hint wrap-anywhere">{{ d.image }}</p></td>
              <td data-label="Modes">{{ d.modes.length ? d.modes.join(' or ') : 'shared' }}</td>
              <td data-label="Server" class="wrap-anywhere">{{ d.server ? d.server.host : 'Managed by Bento' }}</td>
              <td data-label="Used by" class="whole max-w-96">{{ users(data, name).join(', ') || 'Nothing' }}</td>
            </tr>
          </tbody>
        </table>
      </AppPanel>
    </LoadState>
  </div>
</template>
