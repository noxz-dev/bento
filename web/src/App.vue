<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { person } from './format.ts'
import { connection, follow } from './live.ts'
import { hasSession, loadMe, me, signedOut, signInUrl, signOut } from './session.ts'
import { asApiError, closeDialog, dialog, notifyError } from './ui.ts'
import type { ApiError } from './api.ts'
import AppIcon, { type IconName } from './components/AppIcon.vue'
import ErrorNotice from './components/ErrorNotice.vue'
import ToastHost from './components/ToastHost.vue'

const route = useRoute()
const failed = ref<ApiError>()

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
})
watch(() => route.path, closeDialog)

const nav = computed<{ to: string; label: string; icon: IconName }[]>(() => [
  { to: '/environments', label: 'Environments', icon: 'box' },
  { to: '/capacity', label: 'Capacity', icon: 'gauge' },
  { to: '/catalog', label: 'Catalog', icon: 'book' },
  { to: '/audit', label: 'Audit', icon: 'history' },
  { to: '/settings', label: 'Settings', icon: 'sliders' },
])
const live = {
  connecting: { label: 'Connecting', dot: 'bg-zinc-400', title: 'Opening the event stream' },
  live: { label: 'Live', dot: 'bg-ok', title: 'Changes appear by themselves' },
  offline: { label: 'Reconnecting', dot: 'bg-warn', title: 'Changes may be missing until the connection is back' },
}
const leave = () => signOut().catch(notifyError)
</script>

<template>
  <a class="outline-button fixed top-2 left-2 z-50 bg-white not-focus:-translate-y-16 dark:bg-zinc-900" href="#main">Skip to content</a>
  <header class="sticky top-0 z-20 flex h-11 items-center gap-1 border-b border-zinc-200/80 bg-white pr-[max(--spacing(2),env(safe-area-inset-right))] pl-[max(--spacing(3.5),env(safe-area-inset-left))] lg:pl-6 lg:pr-4 dark:border-zinc-800 dark:bg-zinc-900">
    <RouterLink to="/environments" class="focus-ring mr-3 flex h-7 items-center gap-1.5 rounded text-ui font-semibold">
      <svg class="size-4" viewBox="0 0 24 24" aria-hidden="true">
        <g class="fill-zinc-600 dark:fill-zinc-400"><rect x="2" y="3" width="12" height="10" rx="2" /><rect x="16" y="3" width="6" height="10" rx="2" /></g>
        <rect class="fill-accent-600 dark:fill-accent-400" x="2" y="15" width="20" height="6" rx="2" />
      </svg>
      Bento
    </RouterLink>
    <template v-if="hasSession">
      <!-- On a phone the sections move to the bottom, within reach of a thumb. -->
      <nav aria-label="Main" class="fixed inset-x-0 bottom-0 z-20 flex justify-around border-t border-zinc-200/80 bg-white pb-[env(safe-area-inset-bottom)] md:static md:gap-0.5 md:border-0 md:pb-0 dark:border-zinc-800 dark:bg-zinc-900">
        <RouterLink
          v-for="n in nav" :key="n.to" :to="n.to"
          class="focus-ring quiet flex h-13 flex-1 flex-col items-center justify-center gap-0.5 rounded-md text-tiny transition-colors duration-150 hover:text-zinc-800 md:h-7 md:flex-none md:flex-row md:px-2 md:text-xs md:hover:bg-zinc-100 dark:hover:text-zinc-200 md:dark:hover:bg-zinc-800"
          :class="route.path.startsWith(n.to) && 'here'" :aria-current="route.path === n.to ? 'page' : route.path.startsWith(n.to) || undefined"
        ><AppIcon :name="n.icon" class="md:hidden" />{{ n.label }}</RouterLink>
      </nav>
      <p class="ml-auto flex items-center gap-1.5 px-2 text-xs" :class="connection === 'offline' ? 'text-warn-ink font-medium' : 'quiet'" role="status" :title="live[connection].title">
        <i aria-hidden="true" class="size-1.5 rounded-full" :class="live[connection].dot" />{{ live[connection].label }}
      </p>
      <button type="button" class="quiet-button" popovertarget="account" :aria-label="`Account of ${person(me.identity)}`"><AppIcon name="user" /><span class="hidden max-w-44 truncate sm:inline">{{ person(me.identity) }}</span></button>
      <div id="account" popover class="fades float fixed inset-auto top-12 right-2 m-0 w-68 p-3.5 text-ui open:grid open:gap-3 lg:right-4">
        <div>
          <p class="font-medium wrap-anywhere">{{ person(me.identity) }} <span v-if="me.identity.admin" class="tag">Admin</span></p>
          <p class="hint wrap-anywhere">{{ me.identity.id }}</p>
        </div>
        <p v-if="me.quota.environments || me.version" class="hint"><template v-if="me.quota.environments">Owns {{ me.environments }} of {{ me.quota.environments }} environments<br></template><template v-if="me.version">Bento {{ me.version }}</template></p>
        <a v-if="me.password" class="outline-button" href="/auth/password">Change password</a>
        <button type="button" class="outline-button" @click="leave">Sign out</button>
      </div>
    </template>
  </header>

  <main id="main" tabindex="-1" class="outline-none max-md:pb-[calc(3.5rem+env(safe-area-inset-bottom))]">
    <section v-if="signedOut" class="mx-auto mt-[18vh] max-w-sm px-6 text-center">
      <h1 class="text-xl leading-tight font-semibold tracking-tight">Sign in to Bento</h1>
      <p class="quiet mt-1.5 text-sm text-pretty">Feature environments for this platform: what runs, where, and with which branches.</p>
      <a class="main-button mt-5" :href="signInUrl()">Sign in</a>
      <p class="hint mt-6">No sign-in connected yet? Run <code class="code">bento admin-link</code> on the server and open the link it prints.</p>
    </section>
    <section v-else-if="failed" class="mx-auto mt-[18vh] max-w-lg space-y-3 px-4"><h1 class="text-xl font-semibold tracking-tight">Bento cannot be reached</h1><ErrorNotice :error="failed" :retry="begin" /></section>
    <div v-else-if="!hasSession" class="after-a-moment mt-[24vh] grid justify-items-center gap-3" role="status"><p class="quiet text-sm">Opening Bento…</p><div class="loading-bar" aria-hidden="true" /></div>
    <RouterView v-else />
  </main>

  <component :is="dialog.component" v-if="dialog" v-bind="dialog.props" />
  <ToastHost />
</template>

<style scoped>
@reference './style.css';
/* The section shown: tinted like a pressed icon button, or with the bar of the outline on a phone. */
.here {
  @apply font-medium text-zinc-800 dark:text-zinc-200 md:bg-zinc-100 md:dark:bg-zinc-800;
  @variant max-md {
    box-shadow: inset 0 2px var(--color-accent-500);
  }
}
</style>
