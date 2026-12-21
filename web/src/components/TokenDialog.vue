<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { api, type TokenRequest } from '../api.ts'
import { me } from '../session.ts'
import { closeDialog, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import SecretText from './SecretText.vue'

const { after } = defineProps<{ after?: () => void }>()
const kinds: { value: TokenRequest['kind']; label: string; id: string; example: string; text: string }[] = [
  { value: 'agent', label: 'Agent', id: 'Agent name', example: 'review-bot', text: 'Creates and controls environments of its own, within the agent limits. You can manage them too.' },
  { value: 'pipeline', label: 'Pipeline', id: 'Repository', example: 'api', text: 'Reports finished image builds of one repository. It can do nothing else.' },
  { value: 'runner', label: 'Host', id: 'Host name', example: 'host-2', text: 'Joins one new host, once. Use it with bento runner join on that server.' },
]
const admin = me.value.identity.admin
const kind = ref<TokenRequest['kind']>('agent')
const about = computed(() => kinds.find((k) => k.value === kind.value)!)
const name = ref('')
const responsible = ref(me.value.identity.id)
const days = ref(90)
const wrong = ref('')
const token = ref('')
const task = useTask()

async function create() {
  wrong.value = name.value ? '' : `Enter the ${about.value.id.toLowerCase()}, such as ${about.value.example}.`
  if (wrong.value) return void nextTick(() => document.getElementById('t-name')?.focus())
  const made = await task.run(() => api.createToken({
    kind: kind.value, id: name.value,
    responsible: kind.value === 'agent' ? responsible.value : undefined,
    ttl: kind.value === 'runner' || !days.value ? undefined : `${days.value * 24}h`,
  }))
  if (!made) return
  token.value = made.token
  after?.()
}
</script>

<template>
  <AppDialog :title="token ? `Token for ${name}` : 'Create a token'">
    <template v-if="token">
      <p class="strong">Copy it now. It is not shown again.</p>
      <SecretText :value="token" what="the token" />
      <p class="hint">{{ about.text }}</p>
    </template>
    <form v-else id="token" class="stack" novalidate @submit.prevent="create">
      <fieldset v-if="admin">
        <legend class="label">For</legend>
        <div class="segments"><button v-for="k in kinds" :key="k.value" type="button" :aria-pressed="kind === k.value" @click="kind = k.value">{{ k.label }}</button></div>
      </fieldset>
      <p class="hint">{{ about.text }}</p>
      <div class="field">
        <label for="t-name">{{ about.id }}</label>
        <input id="t-name" v-model.trim="name" class="input" autocomplete="off" autocapitalize="none" spellcheck="false" :placeholder="about.example" :aria-invalid="!!wrong" aria-describedby="t-name-e" />
        <p id="t-name-e" class="error">{{ wrong }}</p>
      </div>
      <div v-if="admin && kind === 'agent'" class="field"><label for="t-resp">Responsible person</label><input id="t-resp" v-model.trim="responsible" class="input" type="email" autocomplete="off" /></div>
      <div v-if="kind !== 'runner'" class="field"><label for="t-days">Valid for</label>
        <select id="t-days" v-model.number="days" class="input"><option :value="1">1 day</option><option :value="30">30 days</option><option :value="90">90 days</option><option :value="365">1 year</option></select></div>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button type="button" class="btn" @click="closeDialog">{{ token ? 'Done' : 'Cancel' }}</button>
      <button v-if="!token" form="token" class="btn primary" :disabled="task.busy.value">Create token</button>
    </template>
  </AppDialog>
</template>

<style scoped>
fieldset { margin: 0; padding: 0; border: 0; }
legend { padding: 0; margin-bottom: 0.35rem; }
</style>
