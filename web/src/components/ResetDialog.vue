<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type ResetRequest, type Summary } from '../api.ts'
import { lostWith } from '../actions.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'

const { env, after } = defineProps<{ env: Summary; after?: () => void }>()
/** What the databases hold afterwards: '' for nothing. */
const data = ref('')
const from = useResource(async () => {
  const [saved, status, lost] = await Promise.all([api.savedData(), api.environment(env.name), lostWith(env.name)])
  data.value = status.data ?? ''
  return { names: saved.filter((d) => d.state === 'ready').map((d) => d.name), now: status.data, lost }
})
const request = computed<ResetRequest>(() => (data.value ? { data: data.value } : { empty: true }))
const plan = useResource(async () => (from.data.value ? api.resetData(env.name, { ...request.value, dry_run: true }) : undefined),
  { key: () => [!!from.data.value, data.value].join() })
const task = useTask()
async function reset() {
  if (!(await task.run(() => api.resetData(env.name, { ...request.value, confirm: true })))) return
  closeDialog()
  notify(data.value ? `Loading ${data.value} into ${env.name}.` : `Resetting the data of ${env.name}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Reset the data of ${env.name}?`">
    <p class="text-pretty">Databases and the message broker’s vhost are dropped and created again. Then migrate, bootstrap and seed run.</p>
    <LoadState :of="from" what="saved data" v-slot="{ data: f }">
      <div v-if="f.names.length" class="space-y-1">
        <label for="reset-to" class="label">Start again with</label>
        <select id="reset-to" v-model="data" class="select-field">
          <option value="">Empty databases</option>
          <option v-for="n in f.names" :key="n" :value="n">{{ n }}{{ n === f.now ? ', as it started' : '' }}</option>
        </select>
      </div>
      <LoadState :of="plan" what="the plan"><PlanView v-if="plan.data.value" class="mt-4" :result="plan.data.value" :lost="f.lost" danger /></LoadState>
    </LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" class="danger-button" :disabled="!plan.data.value || !!plan.error.value || task.busy.value" @click="reset">Reset data</button>
    </template>
  </AppDialog>
</template>
