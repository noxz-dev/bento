<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type Summary } from '../api.ts'
import { validDataName } from '../targets.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'

const { env, after } = defineProps<{ env: Summary; after?: () => void }>()
const name = ref(env.name)
const ok = computed(() => validDataName(name.value))
const plan = useResource(async () => (ok.value ? api.saveData(env.name, name.value, true) : undefined), { key: () => name.value })
const task = useTask()
async function save() {
  if (!ok.value || !(await task.run(() => api.saveData(env.name, name.value)))) return
  closeDialog()
  notify(`Saving the data of ${env.name} as ${name.value}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Save the data of ${env.name}`">
    <p class="text-pretty">Other environments can start with this data, and a reset brings it back. The services stop until the copy is made, then start again.</p>
    <form id="save-data" class="space-y-1" novalidate @submit.prevent="save">
      <label for="data-name" class="label">Name</label>
      <!-- Lazy: each name asks the server for a plan. -->
      <input id="data-name" v-model.trim.lazy="name" class="field" autocomplete="off" autocapitalize="none" spellcheck="false" :aria-invalid="!ok" aria-describedby="data-name-hint">
      <p id="data-name-hint" :class="ok ? 'hint' : 'mistake'">Lowercase letters, digits and hyphens, up to 30.</p>
    </form>
    <LoadState v-if="ok" :of="plan" what="the plan"><PlanView v-if="plan.data.value" :result="plan.data.value" /></LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="submit" form="save-data" class="main-button" :disabled="!ok || !plan.data.value || !!plan.error.value || task.busy.value">Save data</button>
    </template>
  </AppDialog>
</template>
