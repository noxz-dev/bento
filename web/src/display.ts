import { ref, watch, watchEffect } from 'vue'
import { useChoice, usePreference } from './preferences.ts'

/** The text sizes of the settings, by how much larger than the default they make the text. */
export const TEXT_SIZES = { small: 0.9, default: 1, large: 1.15, larger: 1.3 } as const
export type TextSize = keyof typeof TEXT_SIZES

export const textSize = useChoice('bento:text-size', Object.keys(TEXT_SIZES) as TextSize[], 'default')
/** Less room around everything, so more rows fit. */
export const compact = usePreference('bento:compact', false)

/** Text and spacing scale with these (see style.css). Set before the first paint, so a large text never jumps. */
watchEffect(() => {
  const root = document.documentElement.style
  root.setProperty('--text-scale', String(TEXT_SIZES[textSize.value]))
  root.setProperty('--density', compact.value ? '0.8' : '1')
})

/** Light or dark, or whatever the system uses. */
export const THEMES = ['system', 'light', 'dark'] as const
export type Theme = (typeof THEMES)[number]
export const theme = useChoice<Theme>('bento:theme', THEMES, 'system')

const systemDark = matchMedia('(prefers-color-scheme: dark)')
const prefersDark = ref(systemDark.matches)
systemDark.addEventListener('change', () => (prefersDark.value = systemDark.matches))

/** `dark:` in style.css follows data-theme, and light-dark() follows color-scheme. */
function apply(dark: boolean): void {
  const root = document.documentElement
  root.dataset.theme = dark ? 'dark' : 'light'
  root.style.colorScheme = dark ? 'dark' : 'light'
}
const isDark = () => (theme.value === 'system' ? prefersDark.value : theme.value === 'dark')
apply(isDark())
// A class, because the page's content policy refuses a style element.
watch(isDark, (dark) => {
  const { classList } = document.documentElement
  classList.add('no-transitions')
  apply(dark)
  void document.body.offsetHeight
  requestAnimationFrame(() => classList.remove('no-transitions'))
})
