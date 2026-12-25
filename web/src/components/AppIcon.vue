<script lang="ts">
// One 24-unit outline set, drawn in the text colour.
const paths = {
  box: 'M4 6a2 2 0 0 1 2-2h12a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z M4 13h16 M12.5 4v9',
  pull: 'M8 5.5a2.2 2.2 0 1 1-4.4 0 2.2 2.2 0 0 1 4.4 0z M5.8 7.7v8.6 M8 18.5a2.2 2.2 0 1 1-4.4 0 2.2 2.2 0 0 1 4.4 0z M20.4 18.5a2.2 2.2 0 1 1-4.4 0 2.2 2.2 0 0 1 4.4 0z M18.2 16.3V8.5a3 3 0 0 0-3-3H12 M14.7 2.8L12 5.5l2.7 2.7',
  data: 'M19 6.5c0 1.4-3.1 2.5-7 2.5S5 7.9 5 6.5 8.1 4 12 4s7 1.1 7 2.5z M5 6.5v11c0 1.4 3.1 2.5 7 2.5s7-1.1 7-2.5v-11 M5 12c0 1.4 3.1 2.5 7 2.5s7-1.1 7-2.5',
  gauge: 'M4 18a9 9 0 1 1 16 0 M12 14l4-5',
  book: 'M5 4h11a3 3 0 0 1 3 3v13H8a3 3 0 0 1-3-3z M5 17a3 3 0 0 1 3-3h11',
  history: 'M3.5 12a8.5 8.5 0 1 0 2.5-6L3.5 8.5 M3.5 4v4.5H8 M12 7.5V12l3 2',
  sliders: 'M4 7h9 M17 7h3 M4 17h3 M11 17h9 M17 7a2 2 0 1 1-4 0 2 2 0 0 1 4 0z M11 17a2 2 0 1 1-4 0 2 2 0 0 1 4 0z',
  plus: 'M12 5v14 M5 12h14',
  search: 'M17.5 11a6.5 6.5 0 1 1-13 0 6.5 6.5 0 0 1 13 0z M20 20l-4.2-4.2',
  copy: 'M9 9h10v11H9z M15 9V4H5v11h4',
  check: 'M5 12.5l4.5 4.5L19 7.5',
  eye: 'M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12z M12 14.5a2.5 2.5 0 1 0 0-5 2.5 2.5 0 0 0 0 5z',
  'eye-off': 'M4 4l16 16 M9.5 5.8A9.6 9.6 0 0 1 12 5.5c6 0 9.5 6.5 9.5 6.5a17 17 0 0 1-2.9 3.6 M6.3 7.7A16.5 16.5 0 0 0 2.5 12S6 18.5 12 18.5c1.5 0 2.8-.4 4-1',
  external: 'M14 4h6v6 M20 4l-9 9 M18 14v6H4V6h6',
  more: 'M12 5.5v.01 M12 12v.01 M12 18.5v.01',
  down: 'M6 9l6 6 6-6',
  up: 'M6 15l6-6 6 6',
  play: 'M7 4.5v15l12-7.5z',
  stop: 'M7 7h10v10H7z',
  refresh: 'M20 11a8 8 0 0 0-14.5-3.5L4 9 M4 4.5V9h4.5 M4 13a8 8 0 0 0 14.5 3.5L20 15 M20 19.5V15h-4.5',
  trash: 'M4 7h16 M10 11v6 M14 11v6 M6 7l1 12a2 2 0 0 0 2 2h6a2 2 0 0 0 2-2l1-12 M9 7V4h6v3',
  close: 'M7 7l10 10 M17 7 7 17',
  alert: 'M12 4L2.5 20h19z M12 10v4.5 M12 17.3v.01',
  info: 'M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z M12 11v5.5 M12 7.7v.01',
  move: 'M4 8h15 M15 4l4 4-4 4 M20 16H5 M9 12l-4 4 4 4',
  download: 'M12 4v11 M7 10.5l5 5 5-5 M4 20h16',
  pin: 'M8 4h8 M9.5 4v6L7 14h10l-2.5-4V4 M12 14v6',
  back: 'M15 5l-7 7 7 7',
  user: 'M12 12a4 4 0 1 0 0-8 4 4 0 0 0 0 8z M4.5 20.5a7.5 7.5 0 0 1 15 0',
} as const
export type IconName = keyof typeof paths
</script>

<script setup lang="ts">
/** 16px in icon buttons and lists, 14px beside small text, where the line is a little stronger. */
withDefaults(defineProps<{ name: IconName; small?: boolean }>(), { small: false })
</script>

<template>
  <svg
    class="shrink-0" :class="small ? 'size-3.5' : 'size-4'" viewBox="0 0 24 24" fill="none" stroke="currentColor"
    :stroke-width="name === 'more' ? 3 : small ? 2 : 1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"
  >
    <path :d="paths[name]" />
  </svg>
</template>
