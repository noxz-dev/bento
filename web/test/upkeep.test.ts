import { describe, expect, it } from 'vitest'
import type { UserInfo } from '../src/api.ts'
import { generated, personState, secretName, shortVersion, ungranted, updateText } from '../src/upkeep.ts'
import { catalog } from '../mock/data.ts'

describe('secrets', () => {
  it('takes the names that the server takes', () => {
    for (const name of ['STRIPE_KEY', 'oauth-client-secret', 'graph.key', '_x']) expect(secretName.test(name)).toBe(true)
    for (const name of ['', '9lives', '-x', 'a b', 'ä', 'a'.repeat(129)]) expect(secretName.test(name)).toBe(false)
  })
  it('names the components that ask without being allowed to', () => {
    expect(ungranted({ grants: ['a'], used_by: ['a', 'b'] })).toEqual(['b'])
  })
  it('finds the generated values of the catalog, in either spelling', () => {
    expect(generated(catalog)).toEqual([{ name: 'internal-key', components: ['admin'] }, { name: 'web-session', components: ['admin', 'web'] }])
  })
})

describe('personState', () => {
  const u = (over: Partial<UserInfo>): UserInfo => ({ id: 'a@x', role: 'member', admin: false, created_at: '', environments: 0, agents: 0, ...over })
  it('says what keeps a person out', () => {
    expect(personState(u({ blocked: true, has_password: true }), 'admin-link').label).toBe('Blocked')
    expect(personState(u({ invited_until: '2027-01-01T00:00:00Z' }), 'admin-link').label).toBe('Invited')
    expect(personState(u({}), 'admin-link').label).toBe('No password')
    expect(personState(u({}), 'oidc').label).toBe('Never signed in')
    expect(personState(u({ last_seen: '2026-01-01T00:00:00Z' }), 'oidc').label).toBe('Active')
  })
})

describe('updates', () => {
  it('speaks of one runner or of several', () => {
    expect(updateText([{ id: 'a' }], '1+x')).toContain('The runner on a downloads bento 1+x')
    expect(updateText([{ id: 'a' }, { id: 'b' }], '1')).toContain('The runners on a, b download')
    expect(shortVersion('0.2.0+abc.dirty')).toBe('0.2.0')
  })
})
