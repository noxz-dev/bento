<script setup lang="ts">
import { api, type SavedData } from '../api.ts'
import { ago, bytes, exact, person, sentence } from '../format.ts'
import { now, openDialog, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import CreateDialog from '../components/CreateDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'

const saved = useResource(api.savedData, { every: (all) => (all?.some((d) => d.state === 'saving') ? 3000 : 30_000) })
const start = (d: SavedData) => openDialog(CreateDialog, { data: d.name })
const remove = (d: SavedData) => openDialog(ConfirmDialog, {
  title: `Delete the saved data ${d.name}?`, verb: 'Delete data', danger: true, done: `Deleted ${d.name}.`, after: saved.refresh,
  text: d.environments.length
    ? `${d.environments.join(', ')} started with it. ${d.environments.length === 1 ? 'It keeps its' : 'They keep their'} data, but a reset then brings empty databases.`
    : 'No environment uses it. This cannot be undone.',
  work: () => api.deleteSavedData(d.name),
})
</script>

<template>
  <div class="page">
    <div class="-ml-2 flex items-center gap-1">
      <RouterLink to="/environments" class="icon-button size-8" aria-label="All environments" title="All environments"><AppIcon name="back" /></RouterLink>
      <h1 class="page-title">Saved data</h1>
    </div>
    <AppPanel title="Copies" hint="A new environment can start with one of these instead of empty databases.">
      <LoadState :of="saved" what="saved data" v-slot="{ data }">
        <EmptyState v-if="!data.length" title="Nothing is saved yet">Prepare an environment with the data you need, then choose “Save data” in its actions.</EmptyState>
        <table v-else class="table folds">
          <caption class="sr-only">Saved data</caption>
          <thead><tr><th>Name</th><th>Databases</th><th>Used by</th><th>Saved by</th><th class="end">Size</th><th class="end">Saved</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody><tr v-for="d in data" :key="d.name">
            <td class="whole wrap-anywhere">
              <p class="font-medium">{{ d.name }}</p>
              <p v-if="d.state === 'saving'" class="hint" role="status">Being saved from {{ d.from }}</p>
              <p v-else-if="d.state === 'failed'" class="mistake">Not saved{{ d.problem ? `. ${sentence(d.problem)}` : '' }}</p>
              <p v-else class="hint">From {{ d.from }}</p>
            </td>
            <td data-label="Databases" :class="{ none: !d.dependencies.length }">{{ d.dependencies.join(', ') }}<p v-if="d.state === 'ready' && d.left_out.length" class="hint">Without {{ d.left_out.join(', ') }}</p></td>
            <td data-label="Used by" class="wrap-anywhere" :class="{ none: !d.environments.length }"><template v-for="(e, i) in d.environments" :key="e">{{ i ? ', ' : '' }}<RouterLink :to="`/environments/${e}`" class="link">{{ e }}</RouterLink></template></td>
            <td data-label="Saved by" class="wrap-anywhere">{{ person(d.created_by) }}</td>
            <td data-label="Size" class="end whitespace-nowrap tabular-nums" :class="{ none: !d.size_bytes }">{{ d.size_bytes ? bytes(d.size_bytes) : '' }}</td>
            <td data-label="Saved" class="end whitespace-nowrap tabular-nums" :title="exact(d.created_at)">{{ ago(d.created_at, now) }}</td>
            <td class="buttons whitespace-nowrap">
              <button v-if="d.state === 'ready'" type="button" class="quiet-button" @click="start(d)">Start environment<span class="sr-only"> with {{ d.name }}</span></button>
              <button v-if="d.role === 'editor' && d.state !== 'saving'" type="button" class="quiet-button" @click="remove(d)">Delete<span class="sr-only"> {{ d.name }}</span></button>
            </td>
          </tr></tbody>
        </table>
      </LoadState>
    </AppPanel>
  </div>
</template>
