<script setup lang="ts">
import { compact, textSize, theme, type TextSize, type Theme } from '../display.ts'
import { me, signedOut } from '../session.ts'
import { api } from '../api.ts'
import { openDialog } from '../ui.ts'
import AppPanel from '../components/AppPanel.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import SegmentedControl from '../components/SegmentedControl.vue'
import ToggleSwitch from '../components/ToggleSwitch.vue'

const appearances: { value: Theme; label: string }[] = [{ value: 'system', label: 'System' }, { value: 'light', label: 'Light' }, { value: 'dark', label: 'Dark' }]
const sizes: { value: TextSize; label: string }[] = [{ value: 'small', label: 'Small' }, { value: 'default', label: 'Default' }, { value: 'large', label: 'Large' }, { value: 'larger', label: 'Larger' }]
const everywhere = () => openDialog(ConfirmDialog, {
  title: 'Sign out everywhere?', verb: 'Sign out everywhere', done: 'Signed out everywhere.',
  text: 'Every browser and command line that is signed in as you has to sign in again, this one too. The tokens of your agents stay valid.',
  work: () => api.signOutUser(me.value.identity.id), after: () => { signedOut.value = true },
})
</script>

<template>
  <AppPanel title="Display" hint="Kept in this browser.">
    <div class="divided">
      <div class="row"><span class="text-ui">Appearance</span><SegmentedControl v-model="theme" label="Appearance" :choices="appearances" /></div>
      <div class="row"><span class="text-ui">Text size</span><SegmentedControl v-model="textSize" label="Text size" :choices="sizes" /></div>
      <ToggleSwitch v-model="compact" class="h-12 w-full flex-row-reverse justify-between px-3.5"><span class="text-ui text-zinc-900 dark:text-zinc-100">Compact layout</span></ToggleSwitch>
    </div>
  </AppPanel>

  <AppPanel v-if="me.identity.kind === 'user'" title="Your account" :hint="me.identity.id">
    <div class="divided">
      <div v-if="me.password" class="row">
        <p class="min-w-0 flex-1 basis-64 text-ui">Password<span class="hint block">Changing it signs you out everywhere else.</span></p>
        <a class="outline-button" href="/auth/password">Change password</a>
      </div>
      <div class="row">
        <p class="min-w-0 flex-1 basis-64 text-ui">Sessions<span class="hint block">For a lost laptop, or a browser that is not yours.</span></p>
        <button type="button" class="outline-button" @click="everywhere">Sign out everywhere</button>
      </div>
    </div>
  </AppPanel>
</template>

<style scoped>
@reference '../style.css';
/* A setting: its name, and the control at the end of the line. */
.row { @apply flex min-h-12 flex-wrap items-center justify-between gap-x-3 gap-y-1.5 py-2 pr-2 pl-3.5; }
</style>
