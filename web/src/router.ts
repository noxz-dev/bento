import { createRouter, createWebHistory } from 'vue-router'
import EnvironmentsView from './views/EnvironmentsView.vue'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', redirect: '/environments' },
    { path: '/environments', component: EnvironmentsView, meta: { title: 'Environments' } },
    {
      path: '/environments/:env',
      component: () => import('./views/EnvironmentView.vue'),
      props: true,
      children: [
        { path: '', name: 'overview', component: () => import('./views/EnvOverview.vue') },
        { path: 'logs', name: 'logs', component: () => import('./views/EnvLogs.vue') },
        { path: 'jobs', name: 'jobs', component: () => import('./views/EnvJobs.vue') },
        { path: 'jobs/:run', name: 'report', component: () => import('./views/EnvReport.vue'), props: (to) => ({ run: to.params.run }) },
        { path: 'history', name: 'history', component: () => import('./views/EnvHistory.vue') },
      ],
    },
    { path: '/saved-data', component: () => import('./views/SavedDataView.vue'), meta: { title: 'Saved data' } },
    { path: '/pull-requests', component: () => import('./views/PullRequestsView.vue'), meta: { title: 'Pull requests' } },
    { path: '/capacity', component: () => import('./views/CapacityView.vue'), meta: { title: 'Capacity' } },
    { path: '/catalog', component: () => import('./views/CatalogView.vue'), meta: { title: 'Catalog' } },
    { path: '/audit', component: () => import('./views/AuditView.vue'), meta: { title: 'Audit' } },
    {
      path: '/settings',
      component: () => import('./views/SettingsView.vue'),
      children: [
        { path: '', component: () => import('./views/SettingsGeneral.vue'), meta: { title: 'Settings' } },
        { path: 'people', component: () => import('./views/SettingsPeople.vue'), meta: { title: 'People' } },
        { path: 'tokens', component: () => import('./views/SettingsTokens.vue'), meta: { title: 'Tokens' } },
        { path: 'secrets', component: () => import('./views/SettingsSecrets.vue'), meta: { title: 'Secrets' } },
        { path: 'network', component: () => import('./views/SettingsNetwork.vue'), meta: { title: 'Outbound calls' } },
        { path: 'system', component: () => import('./views/SettingsSystem.vue'), meta: { title: 'System' } },
      ],
    },
    { path: '/join', component: () => import('./views/JoinView.vue'), meta: { title: 'Join an environment' } },
    { path: '/comment', component: () => import('./views/CommentView.vue'), meta: { title: 'Comment on a preview', bare: true } },
    { path: '/:rest(.*)*', component: () => import('./views/NotFoundView.vue'), meta: { title: 'Page not found' } },
  ],
  scrollBehavior: (to, from, saved) => saved ?? (to.path === from.path ? undefined : { top: 0 }),
})

router.afterEach((to) => {
  const name = to.meta.title ?? to.params.env
  document.title = name ? `${name} – Bento` : 'Bento'
})
export default router

declare module 'vue-router' {
  interface RouteMeta {
    title?: string
    /** A small window of its own, without the sections. */
    bare?: boolean
  }
}
