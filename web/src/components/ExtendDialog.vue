<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type Summary } from '../api.ts'
import { duration, exact, goDuration, time, until } from '../format.ts'
import { me } from '../session.ts'
import { closeDialog, notify, now, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import SegmentedControl from './SegmentedControl.vue'

const { env, after } = defineProps<{ env: Summary; after?: () => void }>()
const choices = [4, 8, 24, 72, 168].map((h) => ({ value: h, label: duration(h * 3_600_000) }))
const hours = ref(24)
const task = useTask()
const until_ = computed(() => new Date(Math.max(time(env.expires_at) ?? 0, now.value) + hours.value * 3_600_000).toISOString())
const max = computed(() => goDuration(me.value.quota.max_lifetime))

async function extend() {
  if (!(await task.run(() => api.extend(env.name, `${hours.value}h`)))) return
  closeDialog()
  notify(`Extended ${env.name}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Extend the lifetime of ${env.name}`">
    <p v-if="env.expires_at">It expires {{ until(env.expires_at, now) }}, on {{ exact(env.expires_at) }}.</p>
    <p v-else class="text-pretty">Its pull requests keep it alive and it has no expiry. Extending gives it a lifetime of its own as well.</p>
    <div class="space-y-1.5">
      <p class="label">Extend by</p>
      <SegmentedControl v-model="hours" label="Extend by" :choices="choices" />
    </div>
    <p>New expiry: <span class="font-medium">{{ exact(until_) }}</span></p>
    <p v-if="max" class="hint">The longest lifetime is {{ duration(max) }}.</p>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" class="main-button" :disabled="task.busy.value" @click="extend">Extend by {{ duration(hours * 3_600_000) }}</button>
    </template>
  </AppDialog>
</template>
