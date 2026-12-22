<script setup lang="ts">
import { nextTick, ref } from 'vue'
import { api, type CatalogView, type SecretInfo } from '../api.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'

const { secret, catalog, after } = defineProps<{ secret?: SecretInfo; catalog?: CatalogView; after?: () => void }>()
const name = ref(secret?.name ?? '')
const value = ref('')
const grants = ref<string[]>([...(secret?.grants ?? [])])
const components = [...new Set([...Object.keys(catalog?.components ?? {}), ...grants.value])].sort()
const wrong = ref({ name: '', value: '' })
const task = useTask()

async function save() {
  wrong.value = {
    name: /^[A-Za-z_][A-Za-z0-9_]*$/.test(name.value) ? '' : 'Use letters, digits and underscores, such as STRIPE_KEY.',
    value: value.value.length >= 8 ? '' : 'Enter a value of at least 8 characters. Shorter ones cannot be hidden in logs.',
  }
  if (wrong.value.name || wrong.value.value) return void nextTick(() => document.querySelector<HTMLElement>('dialog [aria-invalid=true]')?.focus())
  await task.run(() => api.setSecret(name.value, value.value, grants.value))
  if (task.error.value) return
  value.value = ''
  closeDialog()
  notify(`Saved ${name.value}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="secret ? `Replace ${secret.name}` : 'Add a secret'">
    <form id="secret" class="space-y-4" novalidate autocomplete="off" @submit.prevent="save">
      <div v-if="!secret" class="space-y-1">
        <label for="s-name" class="label">Name</label>
        <input id="s-name" v-model.trim="name" class="field" autocomplete="off" autocapitalize="characters" spellcheck="false" placeholder="STRIPE_KEY" :aria-invalid="!!wrong.name" aria-describedby="s-name-e">
        <p id="s-name-e" class="mistake">{{ wrong.name }}</p>
      </div>
      <div class="space-y-1">
        <label for="s-value" class="label">Value</label>
        <input id="s-value" v-model="value" class="field" type="password" autocomplete="new-password" :aria-invalid="!!wrong.value" aria-describedby="s-value-e s-value-h">
        <p id="s-value-e" class="mistake">{{ wrong.value }}</p>
        <p id="s-value-h" class="hint">At least 8 characters. It is encrypted and never shown again. Saving redeploys the components that use it.</p>
      </div>
      <fieldset>
        <legend class="label">Components that may use it</legend>
        <p class="hint mt-1">Asking for it in a repository is not enough. Only the ones you select here receive it.</p>
        <div class="card mt-2 grid grid-cols-[repeat(auto-fill,minmax(8.5rem,1fr))] gap-x-4 px-3.5 py-1.5"><label v-for="c in components" :key="c" class="check"><input v-model="grants" type="checkbox" :value="c">{{ c }}</label></div>
      </fieldset>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button form="secret" class="main-button" :disabled="task.busy.value">Save secret</button>
    </template>
  </AppDialog>
</template>
