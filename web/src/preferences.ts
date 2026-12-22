import { computed, ref, watch, type Ref } from 'vue'

/** One of `choices` that outlives the window. Storage can be unavailable; the choice then resets with every start. */
export function useChoice<T extends string>(key: string, choices: readonly T[], fallback: T): Ref<T> {
  const read = (): T => {
    try {
      const stored = localStorage.getItem(key)
      return choices.find((choice) => choice === stored) ?? fallback
    } catch {
      return fallback
    }
  }
  const choice = ref(read()) as Ref<T>
  watch(choice, (value) => {
    try {
      localStorage.setItem(key, value)
    } catch {}
  })
  return choice
}

/** An on/off choice that outlives the window. */
export function usePreference(key: string, fallback: boolean): Ref<boolean> {
  const choice = useChoice(key, ['on', 'off'], fallback ? 'on' : 'off')
  return computed({ get: () => choice.value === 'on', set: (on) => (choice.value = on ? 'on' : 'off') })
}
