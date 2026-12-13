# Codex API 服务「糖果测降智与自动恢复」工程交接文档（v2 定稿）

> 关联架构讨论线程：[与 gpt-6.3-astra 讨论 Cockpit Tools 测降智切号架构](t3-thread://v2/13113c5d-4148-4045-a2a4-62a20b38fc8c/thread:delegated-task:command%3Amcp%3A8b5429ae-0326-4a43-8313-91a6d7a4866a%3Adelegate-task%3Acockpit-degrade-plugin-discuss-r2)

## 1. 目标与核心原则（Scope）

在 `jlcodes99/cockpit-tools` 内置 **Codex 质量守护模块（Quality Guard）**：

- **唯一测试题**：仅使用内置「糖果推理题（`CANDY_REASONING_PROMPT`）」，不使用鹈鹕动画或其他题库。
- **核心策略（两错摘除、一对加回、短期观察）**：检测到连续两次算错糖果题，自动暂停该账号在 **Codex API 服务** 中的请求分配；后台定时对该隔离账号单独重测糖果题，**一旦重新算对立即自动加回 API 服务**（保留原有权重、子 API Key 绑定、配额保底线等全部配置）。
- **范围边界**：仅控制 API 服务路由资格，不删除服务成员，也不修改「账号总览」写入 `~/.codex/auth.json` 的当前单账号直连登录态。
- **内置原生实现**：作为 Tauri Rust 后端模块运行（支持最小化至系统托盘后台常驻），不使用外部脚本改写 JSON 配置。

---

## 2. 糖果题自动判分协议（Candy Grader Contract）

保留 `pelicanBenchmarks.ts` 中 `CANDY_REASONING_PROMPT` 原文一字不改，仅在后台探测请求末尾追加无提示结构化尾注：

```text
请正常完成上述解答，并在回答最后一行单独输出以下格式的结果，
将各字段的值替换为你计算得到的整数：
<candy_answer>{"min_total":整数,"stars":整数,"rounds":整数}</candy_answer>
```

**Rust 后端唯一权威判分规则**（标准唯一最优解：**21 颗 = 12 五角星 + 9 圆形**）：

| 响应情况 | 判定状态 | 是否计入降智 / 触发恢复 |
|---|---|---|
| 标签合法，且 `min_total == 21 && stars == 12 && rounds == 9` | `Passed` | 正常；若在隔离态则**触发自动加回** |
| 标签合法，但给出其他数值解（如常见的 `23/5/18`、`22`、`27`、`20`） | `Failed` | **计入降智失败** |
| 缺少标签、标签与末段结论矛盾、多个冲突标签、输出截断 | `FormatWarn` / `Inconclusive` / `Invalid` | 否（仅记告警或延后重测，防格式误杀） |
| `HTTP 429 / 401 / 403 / 5xx`、网络超时 | `TransportError` | 否（按限流/授权/网络处理，绝不记为降智） |

---

## 3. 摘除与「恢复自动加回」状态机（Lifecycle & Auto-Rejoin）

```text
Healthy（在 API 服务正常接流）
  │ 糖果题明确 Failed（第 1 次）
  ▼
Suspected（仍在池内，5 分钟后独立上下文复测 1 次）
  ├── 复测 Passed ──────────────→ Healthy
  └── 复测再次 Failed（第 2 次）
        ▼
Quarantined（自动移出 API 服务活跃路由，原成员配置全保留）
  │ 后台按 30m → 1h → 2h → 4h 退避单独重测糖果题（支持手动点「立即复测」）
  │ 任意一次复测 Passed (21, 12, 9)
  ▼
Observing（立即自动加回 API 服务恢复接流，进入 2 小时观察期）
  ├── 观察期内若再次明确 Failed ──→ 无需二次确认，立即重回 Quarantined
  └── 2 小时观察期结束无异常   ──→ Healthy（恢复常规 6h 低频活跃巡检）
```

### 省配额调度约束
- **并发与频率**：后台检测并发固定为 `1`；正常活跃成员默认每 `6 小时` 最多主动检测一次。
- **按需触发**：仅巡检近期实际参与过 API 服务的活跃成员及待确认/已隔离复测队列成员；服务空闲、账号长期未用或剩余配额接近 `accountQuotaFloors` 保底线时自动跳过；休眠唤醒后不集中补跑。

---

## 4. 模块归属与网关集成（Source Ownership）

| 模块 / 文件 | 具体改动 |
|---|---|
| `src-tauri/src/modules/codex_quality_guard/`（新增） | `mod.rs`（生命周期与配置）、`scheduler.rs`（活跃巡检与退避复测调度）、`candy_grader.rs`（`<candy_answer>` 解析校验）、`policy.rs`（状态机与熔断）、`state.rs`（SQLite 持久化） |
| `src-tauri/src/modules/codex_pelican_transport.rs` | 暴露后台单账号探测入口：**绕过网关负载均衡**以定向测已隔离账号、**绕过 `codex_pelican::ACTIVE` 单例锁**以免阻塞界面手动测智商，并对齐成员的 `codex / official` 实际授权路径 |
| `src-tauri/src/models/codex_local_access.rs` & `src/types/codexLocalAccess.ts` | `CodexLocalAccessCollection` 新增 `#[serde(default)] quality_quarantined_account_ids: Vec<String>`（与用户手动暂停 `paused_account_ids` 独立正交） |
| `codex_local_access_service_members.rs` & `codex_local_access_native*.rs` | `service_account_paused()` 并入质量隔离集合；在 `sessionAffinity` 会话粘性命中读取、重试与子 Key 选号入口实时重验资格（`Native` 模式即时无损切号，`Sidecar` 模式等待在途流归零/空闲窗口重载） |
| `src/pages/CodexApiServicePage.tsx` | API 服务页嵌入「自动糖果巡检」开关（仅提醒 / 自动隔离模式、检测模型与推理档位）+ 服务成员列表质量徽标（`🟢 正常` / `🟡 待确认` / `🔴 降智隔离` + `立即复测 / 手动放回`） |

---

## 5. 自动加回与边界保护规则（Safety Guards）

1. **重启不丢复测队列**：`codex_quality_guard.sqlite` 持久化 `quarantined_at`、`next_probe_at`、`backoff_step`、`consecutive_failures`、`observation_until`；Cockpit Tools 重启后自动恢复退避复测调度。
2. **检测结果与网关写盘 CAS 解耦**：日常正常检测不改写 `codex_local_access.json`；复测通过但写盘同步失败时，仅重试配置同步，**不重复消耗配额重跑糖果题**。
3. **版本代数校验（防幽灵恢复）**：发包携带 `(account_id, quarantine_generation, binding_revision)`；若复测期间账号已被用户删除、重新授权或开启新一轮隔离，过期结果直接作废。
4. **手动暂停与配额正交**：复测通过仅清除 `quality_quarantined_account_ids`；若该账号同时存在用户手动暂停（`paused_account_ids`）或配额耗尽，解除质量隔离后仍遵守原有手动暂停/配额冷却规则。
5. **最后可用账号兜底 & 批量异常熔断**：若隔离该账号会导致全局服务池（或某专属子 Key 池）可用账号归零，则阻断自动隔离并告警；短窗口内多账号同时异常时暂停批量自动隔离。
6. **关闭巡检提示**：用户关闭自动巡检时若仍有处于自动隔离中的账号，弹窗提示选择 **「解除自动暂停并关闭」** 或 **「保留暂停并关闭」**（均不影响手动暂停账号）。
