import { createApp } from 'vue'
import { createRouter, createWebHistory } from 'vue-router'
import App from './App.vue'
import Dashboard from './views/Dashboard.vue'
import Nodes from './views/Nodes.vue'
import VMs from './views/VMs.vue'
import Images from './views/Images.vue'
import Volumes from './views/Volumes.vue'
import Security from './views/Security.vue'
import NAT from './views/NAT.vue'
import Traffic from './views/Traffic.vue'
import Tasks from './views/Tasks.vue'
import Audit from './views/Audit.vue'
import Bandwidth from './views/Bandwidth.vue'
import Pools from './views/Pools.vue'
import Alerts from './views/Alerts.vue'
import './style.css'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/', component: Dashboard },
    { path: '/nodes', component: Nodes },
    { path: '/vms', component: VMs },
    { path: '/images', component: Images },
    { path: '/volumes', component: Volumes },
    { path: '/security', component: Security },
    { path: '/nat', component: NAT },
    { path: '/traffic', component: Traffic },
    { path: '/tasks', component: Tasks },
    { path: '/audit', component: Audit },
    { path: '/bandwidth', component: Bandwidth },
    { path: '/pools', component: Pools },
    { path: '/alerts', component: Alerts },
  ],
})

createApp(App).use(router).mount('#app')
