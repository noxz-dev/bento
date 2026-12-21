<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { api } from './api.ts'
import { person } from './format.ts'
import { connection, follow } from './live.ts'
import { hasSession, loadMe, me, signedOut, signInUrl, signOut } from './session.ts'
import { asApiError, closeDialog, dialog, notifyError, theme, type Theme } from './ui.ts'
import type { ApiError } from './api.ts'
import AppIcon, { type IconName } from './components/AppIcon.vue'
import ErrorNotice from './components/ErrorNotice.vue'
import ToastHost from './components/ToastHost.vue'

const route = useRoute()
const failed = ref<ApiError>()
const version = ref('')

async function begin() {
  failed.value = undefined
  try {
    await loadMe()
  } catch (e) {
    if (!signedOut.value) failed.value = asApiError(e)
  }
}
onMounted(begin)

let stop: AbortController | undefined
watch(hasSession, (yes) => {
  stop?.abort()
  if (!yes) return closeDialog()
  stop = new AbortController()
  void follow(stop.signal)
  api.capacity().then((c) => { version.value = c.hosts[0]?.version ?? '' }, () => {})
})
watch(() => route.path, closeDialog)

const nav = computed<{ to: string; label: string; icon: IconName }[]>(() => [
  { to: '/environments', label: 'Environments', icon: 'box' },
  { to: '/capacity', label: 'Capacity', icon: 'gauge' },
  { to: '/catalog', label: 'Catalog', icon: 'book' },
  { to: '/audit', label: 'Audit', icon: 'history' },
  { to: '/settings', label: 'Settings', icon: 'sliders' },
])
const themes: { value: Theme; label: string }[] = [
  { value: 'system', label: 'System' }, { value: 'light', label: 'Light' }, { value: 'dark', label: 'Dark' },
]
const live = { connecting: 'Connecting', live: 'Live', offline: 'Reconnecting' }
const leave = () => signOut().catch(notifyError)
</script>

<template>
  <a class="skip btn" href="#main">Skip to content</a>
  <header class="bar">
    <RouterLink to="/environments" class="brand plain">
      <svg width="22" height="22" viewBox="0 0 22 22" aria-hidden="true"><path fill="currentColor" d="M5 1h7v11H1V5a4 4 0 0 1 4-4zM14 1h3a4 4 0 0 1 4 4v7h-7zM1 14h20v3a4 4 0 0 1-4 4H5a4 4 0 0 1-4-4z" /></svg>
      Bento
    </RouterLink>
    <template v-if="hasSession">
      <nav aria-label="Main">
        <RouterLink v-for="n in nav" :key="n.to" :to="n.to" class="plain"><AppIcon :name="n.icon" :size="17" /><span>{{ n.label }}</span></RouterLink>
      </nav>
      <p class="live" :data-state="connection" role="status" :title="connection === 'live' ? 'Changes appear by themselves' : 'Changes may be missing until the connection is back'">
        <i aria-hidden="true" /><span>{{ live[connection] }}</span>
      </p>
      <button type="button" class="btn quiet user" popovertarget="account" :aria-label="`Account of ${person(me.identity)}`"><AppIcon name="user" /><span class="who">{{ person(me.identity) }}</span></button>
      <div id="account" popover class="account">
        <p class="strong wrap-any">{{ person(me.identity) }}</p>
        <p class="secondary wrap-any">{{ me.identity.id }}</p>
        <p v-if="me.identity.admin"><span class="tag">Admin</span></p>
        <p v-if="me.quota.environments" class="secondary">Owns {{ me.environments }} of {{ me.quota.environments }} environments</p>
        <fieldset>
          <legend class="label">Appearance</legend>
          <div class="segments"><button v-for="t in themes" :key="t.value" type="button" :aria-pressed="theme === t.value" @click="theme = t.value">{{ t.label }}</button></div>
        </fieldset>
        <button type="button" class="btn" @click="leave">Sign out</button>
        <p v-if="version" class="tertiary small">Runner {{ version }}</p>
      </div>
    </template>
  </header>

  <main id="main" tabindex="-1">
    <section v-if="signedOut" class="gate">
      <h1>Sign in to Bento</h1>
      <p>Feature environments for this platform: what runs, where, and with which branches.</p>
      <div class="row"><a class="btn primary" :href="signInUrl()">Sign in</a></div>
      <p class="hint">No sign-in connected yet? Run <code>bento admin-link</code> on the server and open the link it prints.</p>
    </section>
    <section v-else-if="failed" class="gate"><h1>Bento cannot be reached</h1><ErrorNotice :error="failed" :retry="begin" /></section>
    <p v-else-if="!hasSession" class="gate secondary" role="status">Opening Bento…</p>
    <RouterView v-else />
  </main>

  <component :is="dialog.component" v-if="dialog" v-bind="dialog.props" />
  <ToastHost />
</template>

<style scoped>
.skip { position: fixed; top: 0.5rem; left: 0.5rem; z-index: 3; }
.skip:not(:focus) { translate: 0 -4rem; }
.bar {
  position: sticky; top: 0; z-index: 2; display: flex; align-items: center; gap: 0.25rem;
  min-height: 3rem; padding: 0.25rem max(var(--margin), env(safe-area-inset-right)) 0.25rem max(var(--margin), env(safe-area-inset-left));
  background: var(--color-bg-surface); border-bottom: 1px solid var(--color-separator);
}
.brand { display: inline-flex; align-items: center; gap: 0.5rem; margin-inline-end: 1.25rem; font-size: 1.0625rem; font-weight: 700; letter-spacing: -0.01em; }
nav { display: flex; gap: 0.15rem; }
nav a { display: inline-flex; align-items: center; gap: 0.4rem; min-height: 2.25rem; padding: 0 0.65rem; border-radius: var(--radius-control); color: var(--color-text-secondary); font-weight: 500; }
nav a.router-link-active { color: var(--color-text-primary); font-weight: 650; background: var(--color-bg-control-hover); }
@media (hover: hover) { nav a:hover { color: var(--color-text-primary); } }
.live { margin-inline-start: auto; display: inline-flex; align-items: center; gap: 0.4rem; padding-inline: 0.5rem; color: var(--color-text-secondary); font-size: var(--text-small); }
.live i { width: 0.5rem; height: 0.5rem; border: 1.5px solid currentColor; border-radius: 50%; }
.live[data-state="live"] i { border-color: var(--color-ok-text); background: var(--color-ok-text); }
.live[data-state="offline"] { color: var(--color-warn-text); font-weight: 600; }
.account {
  position: fixed; inset: auto; top: 3rem; right: var(--margin); margin: 0; width: 17rem; padding: 1rem;
  border: 0; border-radius: 10px; background: var(--color-bg-raised); color: inherit; box-shadow: var(--shadow-raised);
}
.account:popover-open { display: grid; gap: 0.5rem; }
.account fieldset { margin: 0.25rem 0; padding: 0; border: 0; }
.account legend { padding: 0; margin-bottom: 0.25rem; }
main { outline: none; }
.gate { display: grid; gap: 1rem; max-width: 34rem; margin: 12vh auto 0; padding: 0 var(--margin); }

/* On a phone the sections move to the bottom, within reach of a thumb. */
@media (max-width: 50rem) {
  nav {
    position: fixed; inset: auto 0 0; z-index: 2; justify-content: space-around; gap: 0;
    padding: 0.25rem max(0.25rem, env(safe-area-inset-left)) calc(0.25rem + env(safe-area-inset-bottom));
    background: var(--color-bg-surface); border-top: 1px solid var(--color-separator);
  }
  nav a { flex: 1; flex-direction: column; justify-content: center; gap: 0.1rem; min-height: 3rem; padding: 0; font-size: var(--text-tiny); }
  nav a.router-link-active { background: none; }
  .who { display: none; }
  main { padding-bottom: calc(3.5rem + env(safe-area-inset-bottom)); }
}
</style>
