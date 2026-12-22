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
    ref="button" type="button" :class="iconOnly ? 'icon-button size-7' : 'outline-button'" class="aria-expanded:bg-zinc-100 dark:aria-expanded:bg-zinc-800" :popovertarget="id"
    :aria-label="iconOnly ? label : undefined" aria-haspopup="menu" :aria-expanded="open" @keydown.down.prevent="menu!.showPopover()"
  >
    <AppIcon v-if="iconOnly" name="more" />
    <template v-else>{{ label }}<AppIcon name="down" small /></template>
  </button>
  <div :id="id" ref="menu" popover role="menu" :aria-label="label" class="fades float fixed inset-auto m-0 max-w-76 min-w-52 p-1 text-ui" @toggle="onToggle" @keydown="onKey">
    <button
      v-for="item in items" :key="item.label" type="button" role="menuitem" tabindex="-1"
      class="flex w-full items-start gap-2.5 rounded-lg px-2.5 py-1.5 text-left outline-none focus-visible:bg-zinc-100 dark:focus-visible:bg-zinc-700/60 pointer-coarse:py-2.5"
      :class="item.blocked ? 'quiet cursor-not-allowed' : ['hover:bg-zinc-100 dark:hover:bg-zinc-700/60', item.danger && 'text-bad-ink']"
      :aria-disabled="!!item.blocked" @click="pick(item)"
    >
      <AppIcon v-if="item.icon" :name="item.icon" class="mt-0.5" :class="!item.danger && 'quiet'" />
      <span>{{ item.label }}<small v-if="item.blocked" class="block text-tiny">{{ item.blocked }}</small></span>
    </button>
  </div>
</template>
