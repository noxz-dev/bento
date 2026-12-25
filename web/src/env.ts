import { inject, type ComputedRef, type InjectionKey, type Ref } from 'vue'
import type { CatalogView, Status } from './api.ts'

/** The environment a page is about, for the views below it. */
export interface CurrentEnv {
  env: ComputedRef<Status>
  catalog: Readonly<Ref<CatalogView | undefined>>
  refresh: () => void
}
export const currentEnv: InjectionKey<CurrentEnv> = Symbol('environment')
export const useEnv = () => inject(currentEnv)!
