<script setup lang="ts">
import { onUnmounted } from 'vue'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'

/** For changes the API offers no plan for. */
const { work, done, after } = defineProps<{
  title: string; text: string; verb: string; danger?: boolean
  work: (closed: AbortSignal) => Promise<unknown>; done?: string; after?: () => void
}>()
const task = useTask()
const closed = new AbortController()
onUnmounted(() => closed.abort())
async function go() {
  await task.run(() => work(closed.signal))
  if (task.error.value) return
  closeDialog()
  if (done) notify(done)
  after?.()
}
</script>

<template>
  <AppDialog :title="title">
    <p class="text-pretty">{{ text }}</p>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
      <button type="button" :class="danger ? 'danger-button' : 'main-button'" :disabled="task.busy.value" @click="go">{{ verb }}</button>
    </template>
  </AppDialog>
</template>
