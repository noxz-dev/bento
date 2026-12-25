<script setup lang="ts">
import { computed, ref } from 'vue'
import type { Change } from '../actions.ts'
import { changesNothing } from '../format.ts'
import { closeDialog, notify, useResource, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import LoadState from './LoadState.vue'
import PlanView from './PlanView.vue'
import ToggleSwitch from './ToggleSwitch.vue'

const { change } = defineProps<{ change: Change }>()
const chosen = ref<Record<string, boolean>>(Object.fromEntries((change.options ?? []).map((o) => [o.key, false])))
const plan = useResource(async () => {
  const [result, lost] = await Promise.all([change.preview(chosen.value), change.lost?.() ?? []])
  return { result, lost }
}, { key: () => JSON.stringify(chosen.value) })
const task = useTask()
const danger = computed(() => change.danger || !!plan.data.value?.result.plan.destructive)
const nothing = computed(() => !!plan.data.value && changesNothing(plan.data.value.result))

async function apply() {
  if (!(await task.run(() => change.apply(chosen.value)))) return
  closeDialog()
  notify(change.done)
  change.after?.()
}
</script>

<template>
  <AppDialog :title="change.title">
    <p v-if="change.intro" class="text-pretty">{{ change.intro }}</p>
    <div v-if="change.options?.length" class="card divided">
      <ToggleSwitch v-for="o in change.options" :key="o.key" v-model="chosen[o.key]!" row>{{ o.label }}</ToggleSwitch>
    </div>
    <LoadState :of="plan" what="the plan" v-slot="{ data }"><PlanView :result="data.result" :lost="data.lost" :danger="danger" /></LoadState>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">{{ nothing ? 'Close' : 'Cancel' }}</button>
      <button
        v-if="!nothing" type="button" :class="danger ? 'danger-button' : 'main-button'"
        :disabled="!plan.data.value || task.busy.value" @click="apply"
      >{{ change.verb }}</button>
    </template>
  </AppDialog>
</template>
