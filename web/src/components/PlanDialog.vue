<script setup lang="ts">
import { computed } from 'vue'
import type { Change } from '../actions.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'

const { change } = defineProps<{ change: Change }>()
const plan = useResource(async () => {
  const [result, lost] = await Promise.all([change.preview(), change.lost?.() ?? []])
  return { result, lost }
})
const task = useTask()
const danger = computed(() => change.danger || !!plan.data.value?.result.plan.destructive)
const nothing = computed(() => {
  const r = plan.data.value?.result
  return !!r && !r.changed && !r.plan.actions.length
})

async function apply() {
  if (!(await task.run(change.apply))) return
  closeDialog()
  notify(change.done)
  change.after?.()
}
</script>

<template>
  <AppDialog :title="change.title">
    <p v-if="change.intro">{{ change.intro }}</p>
    <LoadState :of="plan" what="the plan" :rows="3" v-slot="{ data }"><PlanView :result="data.result" :lost="data.lost" /></LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">{{ nothing ? 'Close' : 'Cancel' }}</button>
      <button
        v-if="!nothing" type="button" class="btn" :class="danger ? 'danger' : 'primary'"
        :disabled="!plan.data.value || task.busy.value" @click="apply"
      >{{ change.verb }}</button>
    </template>
  </AppDialog>
</template>
