<script setup lang="ts">
import { nextTick, ref, useId } from 'vue'
import { api, type Identity, type Status } from '../api.ts'
import { person } from '../format.ts'
import { closeDialog, notify, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import AppIcon from './AppIcon.vue'
import ErrorNotice from './ErrorNotice.vue'

const { env, after } = defineProps<{ env: Status; after?: () => void }>()
const owners = ref<Identity[]>([...env.owners])
const added = ref('')
const wrong = ref('')
const id = useId()
const task = useTask()

function add(): boolean {
  const mail = added.value.trim().toLowerCase()
  if (!/^\S+@\S+$/.test(mail)) {
    wrong.value = 'Enter an e-mail address, such as anna@example.com.'
    void nextTick(() => document.getElementById(id)?.focus())
    return false
  }
  if (!owners.value.some((o) => o.kind === 'user' && o.id === mail)) owners.value.push({ kind: 'user', id: mail })
  added.value = wrong.value = ''
  return true
}
async function save() {
  if (added.value.trim() && !add()) return
  if (!(await task.run(() => api.setOwners(env.name, owners.value)))) return
  closeDialog()
  notify(`Saved the owners of ${env.name}.`)
  after?.()
}
</script>

<template>
  <AppDialog :title="`Owners of ${env.name}`">
    <p class="hint">Owners control the environment fully. It counts against the limit of the first one.</p>
    <ul class="list">
      <li v-for="(o, i) in owners" :key="o.kind + o.id">
        <span class="wrap-any">{{ person(o) }} <span v-if="o.name" class="secondary">{{ o.id }}</span> <span v-if="i === 0" class="tag">Counts for the limit</span></span>
        <span class="row tight">
          <button v-if="i" type="button" class="btn quiet" @click="owners.unshift(...owners.splice(i, 1))">Make first</button>
          <button v-if="owners.length > 1" type="button" class="btn quiet icon" :aria-label="`Remove ${person(o)}`" @click="owners.splice(i, 1)"><AppIcon name="close" /></button>
        </span>
      </li>
    </ul>
    <form class="field" @submit.prevent="add">
      <label :for="id">Add an owner by e-mail</label>
      <div class="add">
        <input :id="id" v-model="added" class="input" type="email" inputmode="email" autocomplete="off" placeholder="anna@example.com" :aria-invalid="!!wrong" :aria-describedby="`${id}-e`" />
        <button class="btn">Add</button>
      </div>
      <p :id="`${id}-e`" class="error">{{ wrong }}</p>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">Cancel</button>
      <button type="button" class="btn primary" :disabled="task.busy.value" @click="save">Save owners</button>
    </template>
  </AppDialog>
</template>

<style scoped>
.list li { display: flex; align-items: center; justify-content: space-between; gap: 0.5rem; padding: 0.35rem 0; border-top: 1px solid var(--color-separator); }
.add { display: flex; gap: 0.5rem; }
</style>
