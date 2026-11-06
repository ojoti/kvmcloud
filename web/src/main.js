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
import Settings from './views/Settings.vue'
import './style.css'

// 部署 base 运行时推导：安装器可能把控制台藏在随机后台路径（如 /u-1a2b3c4d/）下。
// 取整页 URL 的目录部分作为路由 base（dev 态为 /，部署态自动带上前缀）；
// API 调用始终用绝对 /api，不受前缀影响。
const pageDir = window.location.pathname.replace(/[^/]*$/, '')
const router = createRouter({
  history: createWebHistory(pageDir.endsWith('/') ? pageDir : pageDir + '/'),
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
    { path: '/settings', component: Settings },
  ],
})

createApp(App).use(router).mount('#app')
