<script setup lang="ts">
import { api } from '../api.ts'
import { ago, exact } from '../format.ts'
import { noAdmin } from '../session.ts'
import { now, openDialog, useResource } from '../ui.ts'
import AppPanel from '../components/AppPanel.vue'
import EgressDialog from '../components/EgressDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import ErrorNotice from '../components/ErrorNotice.vue'
import LoadState from '../components/LoadState.vue'

const catalog = useResource(api.catalog)
const refused = useResource(api.refusedCalls, { every: () => 30_000 })
</script>

<template>
  <AppPanel title="Refused outbound calls" hint="Hosts that environments tried to reach and that no descriptor allows.">
    <template #actions><span v-if="noAdmin" class="hint">An admin can allow a host.</span><button v-else type="button" class="outline-button" @click="openDialog(EgressDialog, { catalog: catalog.data.value, after: refused.refresh })">Change access</button></template>
    <div v-if="!noAdmin && catalog.error.value" class="p-3"><ErrorNotice :error="catalog.error.value" :retry="catalog.refresh" /></div>
    <LoadState :of="refused" what="refused calls" v-slot="{ data }">
      <EmptyState v-if="!data.length" title="No call was refused">When a component calls a host it did not declare, it is listed here.</EmptyState>
      <table v-else class="table folds">
        <caption class="sr-only">Refused outbound calls</caption>
        <thead><tr><th>Host</th><th>Environment</th><th class="end">Calls</th><th class="end">Last</th><th v-if="!noAdmin"><span class="sr-only">Actions</span></th></tr></thead>
        <tbody><tr v-for="c in data" :key="c.env + c.host + c.port">
          <td class="whole wrap-anywhere"><span class="font-medium">{{ c.host }}</span><span class="quiet">:{{ c.port }}</span></td>
          <td data-label="Environment"><RouterLink class="focus-ring rounded hover:underline" :to="`/environments/${c.env}`">{{ c.env }}</RouterLink></td>
          <td data-label="Calls" class="end tabular-nums">{{ c.count }}</td>
          <td data-label="Last" class="end whitespace-nowrap tabular-nums" :title="exact(c.last)">{{ ago(c.last, now) }}</td>
          <td v-if="!noAdmin" class="buttons"><button type="button" class="quiet-button" @click="openDialog(EgressDialog, { call: c, catalog: catalog.data.value, after: refused.refresh })">Allow<span class="sr-only"> {{ c.host }}</span></button></td>
        </tr></tbody>
      </table>
    </LoadState>
  </AppPanel>
</template>
