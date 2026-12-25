// Words and lists for the settings pages that keep an installation in order.
import type { CatalogView, HostVersion, SecretInfo, UserInfo } from './api.ts'

/** "0.2.0+1a2b3c4d" is long for a sentence. */
export const shortVersion = (v: string) => v.split('+')[0]!

export function updateText(hosts: Pick<HostVersion, 'id'>[], to: string): string {
  const who = hosts.length === 1 ? `The runner on ${hosts[0]!.id} downloads` : `The runners on ${hosts.map((h) => h.id).join(', ')} download, one after the other,`
  return `${who} bento ${to} from the control service and ${hosts.length === 1 ? 'starts' : 'start'} again. Environments keep running. A runner that cannot connect with the new program returns to the one that worked before. This takes up to two minutes${hosts.length === 1 ? '.' : ' each, and closing this window leaves out the ones still to come.'}`
}

/** What the server accepts as a name. */
export const secretName = /^[A-Za-z_][A-Za-z0-9_.-]{0,127}$/

/** Components that use a secret without being allowed to. They cannot start. */
export const ungranted = (s: Pick<SecretInfo, 'grants' | 'used_by'>) => s.used_by.filter((c) => !s.grants.includes(c))

/** The random values that every environment gets of its own, and the components that read them. */
export function generated(catalog: CatalogView): { name: string; components: string[] }[] {
  const found = new Map<string, Set<string>>()
  for (const [component, d] of Object.entries(catalog.components)) {
    const texts = [...Object.values(d.config ?? {}), ...Object.values(d.compose.environment ?? {}), ...(d.compose.command ?? []), ...(d.compose.entrypoint ?? [])]
    for (const [, name] of texts.join('\n').matchAll(/\{\{\s*generated\.([A-Za-z_][A-Za-z0-9_-]*)(?:\.base64)?\s*\}\}/g)) {
      found.set(name!, (found.get(name!) ?? new Set()).add(component))
    }
  }
  return [...found].map(([name, c]) => ({ name, components: [...c].sort() })).sort((a, b) => a.name.localeCompare(b.name))
}

export function personState(u: UserInfo, signIn: string): { label: string; mark: 'ready' | 'pending' | 'stopped' } {
  if (u.blocked) return { label: 'Blocked', mark: 'stopped' }
  if (signIn === 'admin-link' && !u.has_password) {
    return u.invited_until ? { label: 'Invited', mark: 'pending' } : { label: 'No password', mark: 'stopped' }
  }
  return { label: u.last_seen ? 'Active' : 'Never signed in', mark: u.last_seen ? 'ready' : 'pending' }
}
