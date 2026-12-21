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
    value: value.value ? '' : 'Enter the value.',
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
    <form id="secret" class="stack" novalidate autocomplete="off" @submit.prevent="save">
      <div v-if="!secret" class="field">
        <label for="s-name">Name</label>
        <input id="s-name" v-model.trim="name" class="input" autocomplete="off" autocapitalize="characters" spellcheck="false" placeholder="STRIPE_KEY" :aria-invalid="!!wrong.name" aria-describedby="s-name-e" />
        <p id="s-name-e" class="error">{{ wrong.name }}</p>
      </div>
      <div class="field">
        <label for="s-value">Value</label>
        <input id="s-value" v-model="value" class="input" type="password" autocomplete="new-password" :aria-invalid="!!wrong.value" aria-describedby="s-value-e s-value-h" />
        <p id="s-value-e" class="error">{{ wrong.value }}</p>
        <p id="s-value-h" class="hint">It is encrypted and never shown again. Containers read the new value when they next start.</p>
      </div>
      <fieldset>
        <legend class="label">Components that may use it</legend>
        <p class="hint">Asking for it in a repository is not enough. Only the ones you select here receive it.</p>
        <div class="grants"><label v-for="c in components" :key="c" class="check"><input v-model="grants" type="checkbox" :value="c" />{{ c }}</label></div>
      </fieldset>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button form="secret" class="btn primary" :disabled="task.busy.value">Save secret</button>
    </template>
  </AppDialog>
</template>

<style scoped>
fieldset { margin: 0; padding: 0; border: 0; }
legend { padding: 0; }
.grants { display: grid; grid-template-columns: repeat(auto-fill, minmax(9rem, 1fr)); gap: 0.1rem 1rem; margin-top: 0.35rem; }
</style>
