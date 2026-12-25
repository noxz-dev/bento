<script setup lang="ts">
import { api, type UserInfo, type UserPatch, type UsersView } from '../api.ts'
import { ago, exact } from '../format.ts'
import { me } from '../session.ts'
import { personState } from '../upkeep.ts'
import { notify, notifyError, now, openDialog, useResource } from '../ui.ts'
import AppIcon from '../components/AppIcon.vue'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import InviteDialog from '../components/InviteDialog.vue'
import LoadState from '../components/LoadState.vue'
import MenuButton, { type MenuItem } from '../components/MenuButton.vue'
import StateMark from '../components/StateMark.vue'
import ToggleSwitch from '../components/ToggleSwitch.vue'

const people = useResource(api.users)
const called = (u: UserInfo) => u.name || u.id
const passwords = (v: UsersView) => v.sign_in === 'admin-link'

const add = (v: UsersView) => openDialog(InviteDialog, { passwords: passwords(v), after: people.refresh })
const change = (u: UserInfo, patch: UserPatch, done: string) => api.changeUser(u.id, patch).then(() => { notify(done); void people.refresh() }, notifyError)
const ask = (props: object) => openDialog(ConfirmDialog, { after: people.refresh, ...props })
const access = (only: boolean) => api.setAccess(only).then(() => { void people.refresh() }, notifyError)

function menu(u: UserInfo, v: UsersView): MenuItem[] {
  const self = u.id === me.value.identity.id ? 'Another admin has to do this for you.' : undefined
  const kept = self ?? (u.fixed ? 'The config file of the server names this admin.' : undefined)
  return [
    ...(passwords(v) ? [{ label: u.has_password ? 'New password link' : 'New link', icon: 'copy' as const, blocked: u.blocked ? 'Unblock the account first.' : undefined, run: () => openDialog(InviteDialog, { person: u, passwords: true, after: people.refresh }) }] : []),
    u.role === 'admin'
      ? { label: 'Make a member', icon: 'user', blocked: kept, run: () => ask({ title: `Make ${called(u)} a member?`, verb: 'Make a member', text: 'They keep working on environments and lose the people, the secrets and the hosts at once.', done: `${called(u)} is a member now.`, work: () => api.changeUser(u.id, { role: 'member' }) }) }
      : { label: 'Make an admin', icon: 'user', run: () => ask({ title: `Make ${called(u)} an admin?`, verb: 'Make an admin', text: 'They control the people, the secrets and the hosts as well.', done: `${called(u)} is an admin now.`, work: () => api.changeUser(u.id, { role: 'admin' }) }) },
    { label: 'Sign out everywhere', icon: 'back', run: () => ask({ title: `Sign ${called(u)} out everywhere?`, verb: 'Sign out', text: 'Every browser and command line of theirs has to sign in again. The tokens of their agents stay valid.', done: `Signed ${called(u)} out.`, work: () => api.signOutUser(u.id) }) },
    u.blocked
      ? { label: 'Unblock', icon: 'check', run: () => void change(u, { blocked: false }, `${called(u)} can sign in again.`) }
      : { label: 'Block', icon: 'stop', danger: true, blocked: kept, run: () => ask({ title: `Block ${called(u)}?`, verb: `Block ${called(u)}`, danger: true, text: `They cannot do anything in Bento from now on${u.agents ? `, and neither can their ${u.agents === 1 ? 'agent' : 'agents'}` : ''}. Their environments stay.`, done: `Blocked ${called(u)}.`, work: () => api.changeUser(u.id, { blocked: true }) }) },
    { label: 'Remove', icon: 'trash', danger: true, blocked: kept, run: () => ask({ title: `Remove ${called(u)}?`, verb: `Remove ${called(u)}`, danger: true, text: `Their account, sessions and tokens are deleted.${passwords(v) || v.invited_only ? '' : ' They can come back through the provider; block them to prevent that.'}${u.environments ? ` The ${u.environments === 1 ? 'environment' : `${u.environments} environments`} they created ${u.environments === 1 ? 'stays' : 'stay'}, and everybody else can go on with ${u.environments === 1 ? 'it' : 'them'}.` : ''}`, done: `Removed ${called(u)}.`, work: () => api.removeUser(u.id) }) },
  ]
}
</script>

<template>
  <LoadState :of="people" what="the people" v-slot="{ data: v }">
    <AppPanel title="People" :hint="passwords(v) ? 'Who may sign in. Everyone chooses a password through a link that you send.' : 'They sign in with your provider. Everyone who did is listed.'">
      <template #actions><button type="button" class="outline-button" @click="add(v)"><AppIcon name="plus" small />Add person</button></template>
      <table class="table folds">
        <caption class="sr-only">People</caption>
        <thead><tr><th>Person</th><th>Role</th><th>State</th><th class="end">Environments</th><th class="end">Agents</th><th class="end">Last seen</th><th><span class="sr-only">Actions</span></th></tr></thead>
        <tbody><tr v-for="u in v.users" :key="u.id">
          <td class="whole wrap-anywhere"><span class="font-medium">{{ called(u) }}</span> <span v-if="u.id === me.identity.id" class="tag">You</span><span v-if="u.name" class="hint block">{{ u.id }}</span></td>
          <td data-label="Role">{{ u.admin ? 'Admin' : 'Member' }}<span v-if="u.fixed || (u.admin && u.role !== 'admin')" class="hint block">{{ u.fixed ? 'From the config file' : 'From the provider' }}</span></td>
          <td data-label="State"><StateMark :state="personState(u, v.sign_in).mark" :label="personState(u, v.sign_in).label" /></td>
          <td data-label="Environments" class="end tabular-nums">{{ u.environments }}</td>
          <td data-label="Agents" class="end tabular-nums">{{ u.agents }}</td>
          <td data-label="Last seen" class="end whitespace-nowrap tabular-nums" :title="u.last_seen && exact(u.last_seen)">{{ u.last_seen ? ago(u.last_seen, now) : 'Never' }}</td>
          <td class="buttons"><MenuButton :label="`Actions for ${called(u)}`" icon-only :items="menu(u, v)" /></td>
        </tr></tbody>
      </table>
    </AppPanel>
    <AppPanel v-if="!passwords(v)" title="Access">
      <ToggleSwitch :model-value="v.invited_only" class="min-h-12 w-full flex-row-reverse justify-between gap-3 px-3.5 py-2" @update:model-value="access">
        <span class="text-ui text-zinc-900 dark:text-zinc-100">Only people on this list<span class="hint block">Otherwise everyone whom the provider lets through may enter, and joins the list then.</span></span>
      </ToggleSwitch>
    </AppPanel>
  </LoadState>
</template>
