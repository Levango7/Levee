# stores/

Pinia store 约定（P0 引入，随改随用）。

## 目录与命名

- 每个 store 一个文件：`src/stores/use<Domain>Store.ts`（例：`useSessionStore`）。
- **Setup store 写法**（组合式，与本项目 composable 风格一致）：

```ts
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'

export const useSessionStore = defineStore('session', () => {
  // state: ref()
  // getters: computed()
  // actions: 普通函数
  return { /* ... */ }
})
```

- store id 用 camelCase 域名（`'session'`、`'targets'`），与文件名 `use<Domain>Store` 对应。

## store vs composable 的分界

- **store = 数据**：跨组件共享的**状态**与其变更动作（会话、目标列表、告警缓冲）。
- **composable = 行为**：无状态或单实例行为（SSE 解析、键盘光标、响应式断言）留在 `composables/`。
- 现有 7 个 composable **不迁移**；P1 起新的共享数据先问「两个组件要同时看它吗」——是则进 store。

## 何时不用 store

- 只服务单个视图的状态：留在视图内。
- 仅派生自 props/emits 的数据：不要进 store（防止 store 成为隐式全局变量桶）。

## 引用

- P1 计划：`useSessionStore` 收敛 `api/client.ts` 的 token 逻辑与 `utils/session.ts`（零行为变更）。
- P2 计划：`useTargetsStore` 消重复请求。
- P3 计划：MonitorView/ChangesView 拆分时 `useAlertStream` 升级为 store。
