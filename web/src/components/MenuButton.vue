<script lang="ts">
import type { IconName } from './AppIcon.vue'
export interface MenuItem { label: string; icon?: IconName; blocked?: string; danger?: boolean; run: () => void }
</script>

<script setup lang="ts">
import { nextTick, ref, useId, useTemplateRef } from 'vue'
import AppIcon from './AppIcon.vue'

defineProps<{ label: string; items: MenuItem[]; iconOnly?: boolean }>()
const id = useId()
const button = useTemplateRef('button')
const menu = useTemplateRef('menu')
const open = ref(false)

async function onToggle(e: ToggleEvent) {
  open.value = e.newState === 'open'
  if (!open.value) return
  await nextTick()
  const [b, m] = [button.value!.getBoundingClientRect(), menu.value!]
  const below = innerHeight - b.bottom > m.offsetHeight + 12
  m.style.top = `${Math.max(8, below ? b.bottom + 4 : b.top - m.offsetHeight - 4)}px`
  m.style.left = `${Math.max(8, Math.min(b.right - m.offsetWidth, innerWidth - m.offsetWidth - 8))}px`
  entries()[0]?.focus()
}
const entries = () => [...menu.value!.querySelectorAll<HTMLElement>('[role=menuitem]')]

function onKey(e: KeyboardEvent) {
  const all = entries()
  const at = all.indexOf(document.activeElement as HTMLElement)
  const to = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: all.length - 1 }[e.key]
  if (e.key === 'Tab') menu.value!.hidePopover()
  if (to === undefined) return
  e.preventDefault()
  all[(to + all.length) % all.length]?.focus()
}
function pick(item: MenuItem) {
  if (item.blocked) return
  menu.value!.hidePopover()
  button.value!.focus()
  item.run()
}
</script>

<template>
  <button
    ref="button" type="button" class="btn" :class="{ icon: iconOnly, quiet: iconOnly }" :popovertarget="id"
    :aria-label="iconOnly ? label : undefined" aria-haspopup="menu" :aria-expanded="open"
  >
    <AppIcon v-if="iconOnly" name="more" />
    <template v-else>{{ label }}<AppIcon name="down" :size="14" /></template>
  </button>
  <div :id="id" ref="menu" popover role="menu" :aria-label="label" @toggle="onToggle" @keydown="onKey">
    <button
      v-for="item in items" :key="item.label" type="button" role="menuitem" tabindex="-1"
      :class="{ danger: item.danger }" :aria-disabled="!!item.blocked" @click="pick(item)"
    >
      <AppIcon v-if="item.icon" :name="item.icon" />
      <span>{{ item.label }}<small v-if="item.blocked">{{ item.blocked }}</small></span>
    </button>
  </div>
</template>

<style scoped>
[popover] {
  position: fixed; inset: auto; margin: 0; padding: 4px; min-width: 13rem; max-width: 19rem;
  border: 0; border-radius: 10px; background: var(--color-bg-raised); color: inherit; box-shadow: var(--shadow-raised);
}
[role='menuitem'] {
  display: flex; align-items: baseline; gap: 0.6rem; width: 100%; min-height: 2rem; padding: 0.35rem 0.6rem;
  border: 0; border-radius: 6px; background: none; color: inherit; font: inherit; text-align: start; cursor: pointer;
}
[role='menuitem'] svg { translate: 0 0.15em; }
[role='menuitem']:focus-visible { outline-offset: -2px; }
.danger { color: var(--color-bad-text); }
[aria-disabled='true'] { color: var(--color-text-tertiary); cursor: not-allowed; }
small { display: block; font-size: var(--text-tiny); }
@media (hover: hover) { [role='menuitem']:not([aria-disabled='true']):hover { background: var(--color-bg-control-hover); } }
@media (pointer: coarse) { [role='menuitem'] { min-height: 2.75rem; align-items: center; } }
</style>
