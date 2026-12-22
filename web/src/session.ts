import { computed, ref } from 'vue'
import { api, ApiError, whenSignedOut, type Me } from './api.ts'

const loaded = ref<Me>()
export const signedOut = ref(false)
/** The caller. Views render only once this is known. */
export const me = computed(() => loaded.value!)
export const hasSession = computed(() => !!loaded.value && !signedOut.value)

whenSignedOut(() => { signedOut.value = true })

export async function loadMe(): Promise<void> {
  loaded.value = await api.me()
  signedOut.value = false
}

export const signInUrl = () =>
  '/auth/login?next=' + encodeURIComponent(location.pathname + location.search)

export async function signOut(): Promise<void> {
  const answer = await fetch('/auth/logout', { method: 'POST', headers: { 'X-Bento-CSRF': '1' }, credentials: 'same-origin' })
  // Saying "signed out" while the session lives on would be the worse mistake.
  if (!answer.ok && answer.status !== 401) throw new ApiError(answer.status, 'internal', 'You are still signed in', 'Unable to sign out. Try again.')
  signedOut.value = true
}
