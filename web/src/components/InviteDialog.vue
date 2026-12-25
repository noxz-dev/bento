<script setup lang="ts">
import { nextTick, onMounted, ref } from 'vue'
import { api, type Invitation, type UserInfo, type UserRole } from '../api.ts'
import { exact } from '../format.ts'
import { closeDialog, useTask } from '../ui.ts'
import AppDialog from './AppDialog.vue'
import ErrorNotice from './ErrorNotice.vue'
import SecretText from './SecretText.vue'
import SegmentedControl from './SegmentedControl.vue'

/** Adds a person, or makes a new link for `person`. */
const { person, passwords, after } = defineProps<{ person?: UserInfo; passwords: boolean; after?: () => void }>()
const roles: { value: UserRole; label: string; text: string }[] = [
  { value: 'member', label: 'Member', text: 'Creates environments and works on all of them.' },
  { value: 'admin', label: 'Admin', text: 'Controls every environment, the people, the secrets and the hosts.' },
]
const email = ref('')
const name = ref('')
const role = ref<UserRole>('member')
const wrong = ref('')
const made = ref<Invitation>()
const task = useTask()

async function invite() {
  wrong.value = /^[^\s@]+@[^\s@]+$/.test(email.value) ? '' : 'Enter an e-mail address, such as anna@example.com.'
  if (wrong.value) return void nextTick(() => document.getElementById('p-email')?.focus())
  made.value = await task.run(() => api.invite({ email: email.value, name: name.value || undefined, role: role.value }))
  if (made.value) after?.()
}
async function link() {
  made.value = await task.run(() => api.userLink(person!.id))
  if (made.value) after?.()
}
onMounted(() => { if (person) void link() })
</script>

<template>
  <AppDialog :title="made ? `${made.user.name || made.user.id} can sign in` : person ? `New link for ${person.name || person.id}` : 'Add a person'">
    <template v-if="made">
      <template v-if="made.link">
        <p>Send this link to {{ made.user.id }}. Whoever opens it chooses the password, so send it to nobody else. Bento sends no mail by itself.</p>
        <div class="card py-1.5 pr-1.5 pl-3.5"><SecretText :value="made.link" what="the link" /></div>
        <p class="hint">It works once, until {{ exact(made.expires_at) }}, and is not shown again.</p>
      </template>
      <p v-else>They sign in with your provider as {{ made.user.id }}. There is no link to send.</p>
    </template>
    <p v-else-if="person && !task.error.value" role="status">Making the link…</p>
    <form v-else-if="!person" id="invite" class="space-y-4" novalidate @submit.prevent="invite">
      <div class="space-y-1">
        <label for="p-email" class="label">E-mail address</label>
        <input id="p-email" v-model.trim="email" class="field" type="email" autocomplete="off" autocapitalize="none" spellcheck="false" :aria-invalid="!!wrong" aria-describedby="p-email-e">
        <p id="p-email-e" class="mistake">{{ wrong }}</p>
      </div>
      <div class="space-y-1"><label for="p-name" class="label">Name <span class="quiet font-normal">(optional)</span></label><input id="p-name" v-model.trim="name" class="field" autocomplete="off"></div>
      <div class="space-y-1.5"><p class="label">Role</p><SegmentedControl v-model="role" label="Role" :choices="roles" /><p class="hint">{{ roles.find((r) => r.value === role)!.text }}</p></div>
      <p v-if="passwords" class="hint">You get a link to send them. They choose a password with it.</p>
    </form>
    <ErrorNotice v-if="task.error.value" :error="task.error.value" />
    <template #footer>
      <button v-if="made || person" type="button" class="main-button" @click="closeDialog">Done</button>
      <template v-else>
        <button type="button" class="outline-button-large" @click="closeDialog">Cancel</button>
        <button form="invite" class="main-button" :disabled="task.busy.value">Add person</button>
      </template>
    </template>
  </AppDialog>
</template>
