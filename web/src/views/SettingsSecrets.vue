<script setup lang="ts">
import { computed } from 'vue'
import { api, type SecretInfo } from '../api.ts'
import { actor, ago, exact } from '../format.ts'
import { generated, ungranted } from '../upkeep.ts'
import { now, openDialog, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import EmptyState from '../components/EmptyState.vue'
import LoadState from '../components/LoadState.vue'
import SecretDialog from '../components/SecretDialog.vue'

const catalog = useResource(api.catalog)
const secrets = useResource(api.secrets)
const own = computed(() => (catalog.data.value ? generated(catalog.data.value) : []))

const edit = (secret?: SecretInfo, only?: 'value' | 'access') => openDialog(SecretDialog, { secret, only, catalog: catalog.data.value, after: secrets.refresh })
const drop = (s: SecretInfo) => openDialog(ConfirmDialog, {
  title: `Delete ${s.name}?`, verb: `Delete ${s.name}`, danger: true, done: `Deleted ${s.name}.`, after: secrets.refresh,
  text: [
    s.used_by.length ? `${s.used_by.join(', ')} cannot start without it.` : 'No component of the catalog uses it.',
    s.environments.length ? `Running now with it: ${s.environments.join(', ')}.` : '',
    'The value cannot be brought back.',
  ].filter(Boolean).join(' '),
  work: () => api.deleteSecret(s.name),
})
</script>

<template>
  <AppPanel title="Shared secrets" hint="The same value for every environment, such as the client secret of a sign-in provider.">
    <template #actions><button type="button" class="outline-button" @click="edit()"><AppIcon name="plus" small />Add secret</button></template>
    <LoadState :of="secrets" what="secrets" v-slot="{ data }">
      <EmptyState v-if="!data.length" title="No secrets yet">Write <code v-pre class="code">{{ secret.NAME }}</code> in a component’s config, then add its value here.</EmptyState>
      <table v-else class="table folds">
        <caption class="sr-only">Shared secrets</caption>
        <thead><tr><th>Name</th><th>May use it</th><th>Uses it</th><th>Changed</th><th><span class="sr-only">Actions</span></th></tr></thead>
        <tbody><tr v-for="s in data" :key="s.name">
          <td class="whole wrap-anywhere"><code class="code font-medium">{{ s.name }}</code></td>
          <td data-label="May use it"><span v-if="!s.grants.length" class="quiet">No component</span>{{ s.grants.join(', ') }}</td>
          <td data-label="Uses it">
            <span v-if="!s.used_by.length" class="quiet">No component</span>{{ s.used_by.join(', ') }}
            <p v-if="!s.missing && ungranted(s).length" class="flex items-center gap-1 text-xs text-warn-ink"><AppIcon name="alert" small />Not allowed: {{ ungranted(s).join(', ') }}</p>
            <p v-if="s.environments.length" class="hint">In {{ s.environments.join(', ') }}</p>
          </td>
          <td data-label="Changed" class="wrap-anywhere">
            <span v-if="s.missing" class="inline-flex items-center gap-1 font-medium text-warn-ink"><AppIcon name="alert" small />No value yet</span>
            <template v-else><span :title="exact(s.updated_at)">{{ ago(s.updated_at, now) }}</span> <span class="quiet">by {{ actor(s.updated_by).id }}</span></template>
          </td>
          <td class="buttons"><span class="inline-flex">
            <button v-if="s.missing" type="button" class="outline-button" @click="edit(s)">Set value<span class="sr-only"> of {{ s.name }}</span></button>
            <template v-else>
              <button type="button" class="quiet-button" @click="edit(s, 'value')">Replace<span class="sr-only"> {{ s.name }}</span></button>
              <button type="button" class="quiet-button" @click="edit(s, 'access')">Access<span class="sr-only"> to {{ s.name }}</span></button>
              <button type="button" class="quiet-button" @click="drop(s)">Delete<span class="sr-only"> {{ s.name }}</span></button>
            </template>
          </span></td>
        </tr></tbody>
      </table>
    </LoadState>
  </AppPanel>

  <AppPanel title="Generated values" hint="Random, and different in every environment, such as a session password. Nobody sets or sees them.">
    <LoadState :of="catalog" what="the catalog">
      <EmptyState v-if="!own.length" title="No component asks for one">Write <code v-pre class="code">{{ generated.NAME }}</code> in a component’s config. Components that use the same name get the same value within an environment.</EmptyState>
      <table v-else class="table folds">
        <caption class="sr-only">Generated values</caption>
        <thead><tr><th>Name</th><th>Uses it</th></tr></thead>
        <tbody><tr v-for="g in own" :key="g.name"><td class="whole"><code class="code font-medium">{{ g.name }}</code></td><td data-label="Uses it">{{ g.components.join(', ') }}</td></tr></tbody>
      </table>
    </LoadState>
  </AppPanel>
</template>
