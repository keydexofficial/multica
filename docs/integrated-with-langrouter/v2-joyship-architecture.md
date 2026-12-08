# Joyship 架构方案（v2）

> 内部设计文档，仅用于 joyship 项目内部讨论。请勿提交到 Multica 上游仓库。
> 本文替代 v1 的“身份桥接”思路，给出以 langrouter + multica 为零件构建新 SaaS 的可靠架构。

- 版本：v2
- 日期：2026-11-29
- 目标：以 LangRouter（ui / api / gateway / worker）与 Multica（server / cli + daemon / web）为基础，构建新 SaaS 产品 **joyship**（类 Lovable / base44 的 AI 应用构建平台）。
- 核心变化：**去掉 HTTP 身份桥接**，改为“单一 better-auth 会话 + 共享 Postgres 直连校验”。

---

## 0. 前置约束（go / no-go）

### 0.1 Multica 许可证

`LICENSE` Part I 第 1.a 条：

- 未经 producer 商业许可，**不得**用 Multica 源码提供面向第三方的托管服务，或将其嵌入面向第三方商业分发的产品；
- 明确覆盖 SaaS、managed service、集成进另一商业产品；**免费对外服务也受限**；
- 1.b 条要求保留 Multica logo、产品名、版权信息，除非获得 branding waiver；
- `server/ee/`、`packages/ee/` 另有商业许可，当前为 placeholder（未授予任何权利）。

**结论：joyship 对外 SaaS 上线前必须取得 Multica 商业许可（及品牌豁免）。**

### 0.2 LangRouter 许可证

- `ee/` 之外为 **AGPLv3**；`ee/` 为 LangRouter Enterprise License。
- 若 joyship 是网络服务，AGPL 的网络使用条款要求向用户提供对应源码，除非另有许可。
- 若 LangRouter 为自有项目，可按自身意愿处理；否则需评估合规。

---

## 1. 设计原则

1. **单一身份源**：better-auth 是唯一会话系统，不存在第二套登录、第二个 JWT 密钥。
2. **本地投影，不远程鉴权**：Multica 需要本地 `user` 行满足外键；通过同一数据库内的幂等投影维护，热路径无跨服务 HTTP。
3. **按域分库**：认证/计费域与工作台域各自拥有数据库，避免表名冲突和迁移工具互相污染。
4. **机器凭证与浏览器会话分离**：浏览器用 better-auth session cookie；Desktop / CLI / Mobile / Daemon 用 PAT（复用 Multica 现有机制），由浏览器授权后签发。
5. **失败关闭**：认证库不可用时返回 503，不放行。
6. **可重建**：本地用户投影可从认证库重建，不承担权威数据。

---

## 2. 总体架构

### 2.1 组件与职责

| 服务 | 来源 | 职责 | 认证方式 |
| --- | --- | --- | --- |
| `apps/ui` | langrouter | 账户、组织、团队、账单、API Key、模型控制台 | better-auth cookie |
| `apps/api` | langrouter | better-auth、organization/project/apiKey、计费 | better-auth（自身） |
| `apps/gateway` | langrouter | LLM 网关、计量、日志 | API Key |
| `apps/worker` | langrouter | 日志聚合、额度、邮件 | 内部 |
| `server/` | multica | workspace/issue/agent/task/runtime/daemon | session cookie（Web）+ PAT（机器端） |
| `apps/web` | multica | 工作台 UI；反代 `/api`、`/ws` 到 Go | better-auth cookie |
| `cli` + daemon | multica | 本地/云端 runtime，执行 agent | PAT |

### 2.2 拓扑

```
                         ┌──────────────────────────┐
   browser ────────────▶ │ joyship.com  (apps/ui)   │
                         │ 登录 / 账户 / 账单 / Key  │
                         └──────────────┬───────────┘
                                        │ cookie (.joyship.com)
   browser ────────────▶ ┌──────────────▼───────────┐   /api /ws 反代
                         │ app.joyship.com(apps/web)│ ───────────────┐
                         └──────────────────────────┘                │
                                                                     ▼
   browser/api client ─▶ ┌──────────────────────────┐      ┌──────────────────┐
                         │ api.joyship.com (apps/api)│     │  server/ (Go)    │
                         │ better-auth + 计费        │     │  multica 业务    │
                         └───────┬──────────┬────────┘     └───────┬──────────┘
                                 │          │                      │
                                 │          │ 只读会话校验          │
                                 │          └──────────────────────┤
                                 ▼                                 ▼
                        ┌─────────────────┐              ┌──────────────────┐
                        │ joyship_auth DB │              │ joyship_work DB  │
                        │ better-auth     │              │ multica 全部表    │
                        │ org/project/key │              │ + 用户投影        │
                        └────────┬────────┘              └──────────────────┘
                                 │
   agent/daemon ────────────────▶ apps/gateway (llm.joyship.com) + Redis
```

### 2.3 数据流要点

- 浏览器所有请求发往 Next；Next 反代到 Go，cookie 原样转发。Go 直接读 `joyship_auth.session` 校验。
- apps/api 与 apps/web 共享 `.joyship.com` cookie，登录一次全站可用。
- Agent 只访问 gateway（模型）与 Go server（任务），不持有用户会话。
- gateway 只认 API Key，不参与用户会话。

---

## 3. 身份与会话设计

### 3.1 better-auth 会话机制（代码依据）

- 配置：`apps/api/src/auth/config.ts`（`basePath /auth`、`crossSubDomainCookies`、30 天 `expiresIn`、1 天 `updateAge`、5 分钟 `cookieCache`）。
- 表：`packages/db/src/schema.ts:56-74`
  - `session(id, token UNIQUE, user_id, expires_at, ip_address, user_agent, ...)`
  - `session.token` 为数据库中的原始 token。
- Cookie：`better-auth.session_token`（HTTPS 下为 `__Secure-better-auth.session_token`），值为 `token.signature`；`session_data` 是可选缓存。
- `getSession` 以 token 查 DB；`session_data` 只是缓存，**DB 权威**。

### 3.2 Go 侧校验（替代桥接）

新增只读认证库连接池（`AUTH_DATABASE_URL`），每个请求：

```sql
SELECT s.user_id, s.expires_at, u.email, u.name, u.image
FROM session s
JOIN "user" u ON u.id = s.user_id
WHERE s.token = $1;
```

- 校验 `expires_at > now()`；
- 可选：用 `AUTH_SECRET` 对 cookie 的 signature 做 HMAC-SHA256（base64url 无填充）校验，作为纵深防御；
- 忽略 `session_data` 缓存，避免缓存与吊销不一致；
- 结果写入 `X-User-ID`（本地 UUID）后，业务代码零改动。

**这不是桥接**：没有跨服务 HTTP 调用，没有第二套 token，会话吊销由删除 session 行立即生效。

### 3.3 本地用户投影

Multica 的 `"user"` 是本地 UUID，且被 17+ 张表外键引用。保留本地行，新增：

```sql
ALTER TABLE "user" ADD COLUMN auth_user_id TEXT;
CREATE UNIQUE INDEX CONCURRENTLY user_auth_user_id_key ON "user"(auth_user_id);
```

> 按仓库规则：并发索引单独一个迁移文件，并在 `server/cmd/migrate/main.go` 注册清理。示例编号 758/759，合并前按规则重新编号。

首次见到某 auth 用户时执行幂等 upsert：

```sql
INSERT INTO "user" (auth_user_id, email, name, avatar_url)
VALUES ($1, $2, $3, $4)
ON CONFLICT (auth_user_id) DO UPDATE
  SET email = EXCLUDED.email,
      name = EXCLUDED.name,
      avatar_url = EXCLUDED.avatar_url
RETURNING *;
```

- 热路径先按 `auth_user_id` 查询；缺失才插入。
- 资料变更通过 `/api/me` 或定时任务从认证库同步，避免每请求写入。
- 投影可随时重建（见 §9.3）。

### 3.4 会话安全

| 项 | 方案 |
| --- | --- |
| Cookie | better-auth 默认 `HttpOnly`、`SameSite=Lax`、HTTPS 下 `Secure`，域 `.joyship.com` |
| CSRF | 保留 `SameSite=Lax`；对写请求增加 `Origin`/`Referer` 白名单校验（`server/internal/middleware`） |
| 吊销 | 删除 `session` 行；按设备独立会话，可按设备登出 |
| 登出 | 由 apps/api 的 `sign-out` 处理（浏览器直接调用或 Go 转发）；Go 删除本地无状态缓存（如有） |
| 缓存 | 初始不做；如加，TTL ≤ 60s，并接受最坏 60s 吊销延迟 |
| 故障 | 认证库不可达 → 503，fail closed |
| 旧 JWT | 删除 `JWT_SECRET`、`issueJWT`、`sid`、`/api/auth/refresh`，消除第二套鉴权路径 |

### 3.5 机器凭证（Desktop / CLI / Mobile / Daemon）

复用 Multica 现有 PAT：

- 浏览器已登录 → 调用 Go `POST /api/cli-token`（现有端点），但**改为签发 PAT**，而不是 JWT。
- CLI 复用现有 localhost 回调（`server/cmd/multica/cmd_auth.go`）。
- Desktop 复用现有浏览器 handoff；回调拿到 PAT 后存本地。
- Mobile 使用自定义 scheme / universal link 回调，同样换 PAT。
- daemon 继续用 PAT / `mdt_`；task token `mat_` 不变。

好处：不引入 bearer session，不让 Go 写认证库，PAT 的哈希存储、过期、吊销、`last_used` 全部现成。

> WebSocket：Web 走 session cookie；Desktop 走首帧 PAT（现有 `PATResolver`）。

---

## 4. 数据模型

### 4.1 两个数据库

| 库 | 归属 | 迁移工具 | 内容 |
| --- | --- | --- | --- |
| `joyship_auth` | apps/api / gateway / worker | drizzle-kit | `user/session/account/verification/passkey`、`organization/user_organization`、`project/api_key`、`log`、计费 |
| `joyship_work` | server/ (Go) | multica migrations | `"user"`、`workspace/member`、`issue/project/agent/task/runtime`、PAT/task token |

选择两库而非一库的原因：

- 表名冲突：`user`、`project` 两边都有（实测交集）；
- 迁移体系不同：multica 自研顺序 SQL 迁移 vs drizzle-kit；
- 故障隔离与权限隔离：Go 对 auth 库只读。

同一 Postgres 集群即可，备份/运维统一；不建跨库外键（沿用 Multica “应用层校验”规则）。

### 4.2 领域映射

| 概念 | langrouter | multica | 决策 |
| --- | --- | --- | --- |
| 用户身份 | `user(id text)` | `"user"(id uuid)` | auth 为权威；multica 保留投影 |
| 租户 | `organization` | `workspace` | **1:1** |
| AI 计量单元 | `project` + `api_key` | — | 每个 workspace 一个 gateway project + key |
| 工作台分组 | — | `project(workspace_id)` | 保留 multica 语义 |
| 成员 | `user_organization(owner/admin/developer)` | `member(owner/admin/member)` | organization 成员为权威，投影到 `member` |
| 角色映射 | owner/admin/developer | owner/admin/member | owner→owner，admin→admin，developer→member |
| 计费 | organization.plan/credits/stripe | 云端 billing/seat | 以 langrouter 为准；关闭 multica 云端 billing |

### 4.3 开通与一致性

- 创建 organization → 幂等创建 workspace + `member(owner)` + gateway project/key。
- 跨库无法事务：使用 **outbox / 幂等补偿**；每一步都以 organization 或 workspace 的 id 作为幂等键。
- 成员变更以 organization 为入口，投递到 `member` 投影；读取权限时若投影缺失可即时修复。
- 删除 organization：先冻结 workspace（禁止写入），再异步清理；不做级联删除（沿用 Multica 规则）。

---

## 5. Agent → Gateway 接入

Multica agent 支持 `custom_env`（`server/migrations/040_agent_custom_env.up.sql`），Claude/Codex 等读取 `ANTHROPIC_BASE_URL` 等变量（`server/pkg/agent/claude.go:354`）。

方案：

- workspace 开通时创建 langrouter project + `api_key`，密钥加密存储在 workspace settings（或独立表）。
- 任务下发时由 Go 注入：
  - `ANTHROPIC_BASE_URL=https://llm.joyship.com`
  - `ANTHROPIC_AUTH_TOKEN=<workspace gateway key>`
  - `OPENAI_BASE_URL=https://llm.joyship.com/v1`
  - `OPENAI_API_KEY=<workspace gateway key>`
- 计量与配额完全由 gateway + worker 负责；multica 的 usage 仅作展示。
- 轮换：workspace 级密钥轮换即可；如需更细粒度，可在 langrouter 增加 key TTL 后再做“每任务临时 key”。

注意：`api_key` 当前无 `expires_at` 字段（`packages/db/src/schema.ts:313-340`），因此不做每任务签发，避免 key 膨胀。

---

## 6. 仓库与部署

### 6.1 新 monorepo 结构

```
joyship/
  apps/
    ui/        # 来自 langrouter/apps/ui
    api/       # 来自 langrouter/apps/api
    gateway/   # 来自 langrouter/apps/gateway
    worker/    # 来自 langrouter/apps/worker
    web/       # 来自 multica/apps/web
    mobile/    # 可选，来自 multica/apps/mobile
  packages/
    db/ cache/ models/ shared/ ...      # langrouter
    core/ ui/ views/ plugin-sdk/ ...    # multica（必要时重命名避免冲突）
  server/      # 来自 multica/server（Go module）
  deploy/      # compose / helm / caddy
```

注意：

- 合并 pnpm workspace 时处理包名冲突（langrouter 的 `ui`、`api` 与 multica 的 `@multica/ui` 等）。
- 保留两个独立的迁移目录与执行入口，不要合并迁移历史。
- Go module 路径需改为 joyship 的 module path（或保留并 vendor）。

### 6.2 环境变量（关键项）

| 变量 | 服务 | 说明 |
| --- | --- | --- |
| `AUTH_DATABASE_URL` | Go server | 认证库**只读**连接 |
| `DATABASE_URL` | Go server | 工作库 |
| `AUTH_SECRET` | apps/api、Go | better-auth 签名密钥（Go 用于可选 HMAC 校验） |
| `AUTH_API_URL` | Go、web | apps/api 地址（登出转发） |
| `AUTH_UI_URL` / `NEXT_PUBLIC_AUTH_URL` | web、desktop | 登录页地址 |
| `COOKIE_DOMAIN=.joyship.com` | apps/api | 跨子域 cookie |
| `ORIGIN_URLS` | apps/api | trusted origins（含 app/ui 子域） |
| `GATEWAY_PUBLIC_URL` | Go | 注入 agent 的 base URL |
| `GATEWAY_SERVICE_TOKEN` | Go | 调 apps/api 管理 project/key 的服务凭证 |

### 6.3 反代

- `apps/web` 的 `/api`、`/ws` 反代到 Go；**移除 `/auth/*` 反代**（认证改由 apps/api 提供）。
- `apps/web` 的登录重定向判断改读 better-auth cookie（或由 `apps/ui` 登录成功后写 `.joyship.com` 的 `multica_logged_in`）。
- TLS 与 cookie 域必须一致，否则登录态无法跨子域。

---

## 7. 具体改动清单

### 7.1 Go server

| 文件 | 改动 | 说明 |
| --- | --- | --- |
| `server/internal/hostauth/verifier.go` | 新增 | 认证库只读池 + `Verify(token) (Identity, error)`；契约测试 |
| `server/internal/hostauth/projection.go` | 新增 | `EnsureUser(authIdentity)` 幂等 upsert |
| `server/internal/middleware/auth.go` | 修改 | 删除 JWT 分支；新增 host session 分支（cookie） |
| `server/internal/middleware/origin.go` | 新增 | 写请求 Origin/Referer 白名单 |
| `server/internal/realtime/hub.go` | 修改 | cookie 握手支持 better-auth cookie；PAT 路径不变 |
| `server/internal/handler/auth.go` | 删除/改写 | 移除 send-code/verify-code/google/issueJWT/refresh；`IssueCliToken` 改为签发 PAT |
| `server/cmd/server/router.go` | 修改 | 移除本地 auth 路由；挂 Origin 中间件 |
| `server/cmd/server/main.go` | 修改 | 初始化认证库只读池；未配置时启动失败（生产） |
| `server/internal/handler/config.go` | 修改 | 暴露 `auth_login_url`、关闭本地 signup |
| `server/migrations/758_*.up.sql` | 新增 | `"user".auth_user_id` 列 |
| `server/migrations/759_*.up.sql` | 新增 | 唯一索引 CONCURRENTLY（单独文件） |
| `server/cmd/migrate/main.go` | 修改 | 注册并发索引清理 |
| `server/internal/daemon/execenv/*` | 修改 | 注入 gateway base URL + key |
| `server/internal/handler/agent_env.go` | 参考 | 复用 custom_env 机制，不改协议 |

### 7.2 前端（web / core / views）

| 文件 | 改动 |
| --- | --- |
| `packages/core/auth/store.ts` | 移除 `sendCode/verifyCode/loginWithGoogle`；保留 `loginWithToken`（PAT）与 `sessionExpired` |
| `packages/core/api/client.ts:1462-1511` | 移除本地 auth 方法 |
| `packages/views/auth/login-page.tsx` | 改为跳转 `${AUTH_UI_URL}/login?redirect=...` 或嵌入 better-auth client |
| `packages/core/platform/auth-initializer.tsx` | 基本不变（仍以 `/api/me` 探测） |
| `apps/web/next.config.ts` / `apps/web/proxy.ts` | 移除 `/auth/*` 反代；登录判断改读 better-auth cookie |
| `apps/web/features/auth/auth-cookie.ts` | 视方案保留 `multica_logged_in`（由登录页写入） |

### 7.3 Desktop / CLI / Mobile

| 文件 | 改动 |
| --- | --- |
| `server/cmd/multica/cmd_auth.go` | 回调拿到 PAT；token 校验前缀不变 |
| `apps/desktop/src/main/auth-session-coordinator.ts` | 浏览器授权后存 PAT |
| `apps/desktop/src/renderer/src/platform/auth-session-bridge.tsx` | 适配 PAT |
| `apps/mobile/data/auth-store.ts` | 改为设备授权换 PAT |
| `apps/mobile/data/secure-storage.ts` | 不变 |
| daemon | 不改（PAT/`mdt_`/`mat_` 均保留） |

### 7.4 LangRouter 侧

| 文件 | 改动 |
| --- | --- |
| `apps/api/src/auth/config.ts` | 确认 cookie 域、trusted origins、SameSite；按需启用 `bearer`（本方案不需要） |
| `apps/api/src/routes/*` | 增加内部服务接口：创建 project / 轮换 key（`GATEWAY_SERVICE_TOKEN` 鉴权） |
| `packages/db/src/schema.ts` | 不需要改 better-auth 表结构 |
| `apps/gateway/src/*` | 不需要为 joyship 改动；沿用 API Key 鉴权与计量 |

---

## 8. 分阶段落地

### 阶段 0：许可与品牌
- Multica 商业许可 / branding waiver；
- LangRouter AGPL / 企业许可确认；
- 产品名、域名、logo 策略。

### 阶段 1：统一部署与身份
- 搭建 joyship monorepo 与两库；
- 实现 Go host session 校验 + 用户投影；
- 移除 Multica 本地认证与 JWT；
- Web 登录跳转 host 登录，验证跨子域 cookie、WS、登出。

### 阶段 2：租户与权限
- organization ↔ workspace 1:1 开通；
- 成员/角色投影；
- 关闭 multica 云端 billing 路径，账单归 langrouter organization。

### 阶段 3：Gateway 接入
- 每 workspace 建 project + key；
- 任务注入 base URL + key；
- 校验用量、配额与日志。

### 阶段 4：多端与清理
- Desktop / CLI / Mobile 设备授权换 PAT；
- 删除 JWT/SID/CSRF 遗留代码与文档；
- 补齐 e2e：登录、邀请、跨子域、登出、吊销。

---

## 9. 测试与运维

### 9.1 契约测试（关键）

- 固定 `better-auth` 版本；
- Go 测试：在临时 schema 建 `session/user`，插入会话，验证 `Verify` 的 token 解析、过期、未知用户；
- CI 增加 schema 列校验，防止升级 better-auth 后静默漂移。

### 9.2 端到端

- 浏览器：ui 登录 → app 子域免登录 → `/api/me` 200 → WS 连接；
- 登出后：cookie 失效、WS 断开、旧 session 行删除；
- 设备吊销：删除某设备 PAT 后该端 401，其他端不受影响；
- 认证库不可达：返回 503，不返回 200。

### 9.3 投影重建

- 提供一次性任务：从 `joyship_auth.user` 批量 upsert 到 `joyship_work."user"`；
- 投影是派生数据，任何时候可重建，不参与权威判定。

### 9.4 运维

- 两库同集群、独立备份；恢复后投影允许短暂滞后，下一次请求自愈；
- Redis 共享但按前缀隔离（multica rate limit / langrouter cache）；
- gateway、worker、api、Go server 独立扩缩容。

---

## 10. 被否决的方案

| 方案 | 否决原因 |
| --- | --- |
| HTTP 身份桥接（v1） | 多网络故障点；无法吊销；两套身份易漂移 |
| 共享 `JWT_SECRET`，由 langrouter 直接签 multica JWT | 密钥扩散；无吊销；两套 token 格式 |
| 每请求远程调 better-auth | 热路径强依赖；延迟与可用性差 |
| 合并 user 表 / 把 multica user.id 改为 text | 17+ 外键、大量 `pgtype.UUID`、sqlc 全量重生成，风险过高 |
| 第一步就做 OIDC | 两端都要新增能力，标准但成本最高；本方案已能获得同等可靠性 |

---

## 11. 风险与开放决策

1. **许可**：Multica 商业许可、品牌豁免；LangRouter AGPL 处理方式。
2. **租户基数**：organization ↔ workspace 是 1:1 还是 1:N。
3. **两库 vs 单库分 schema**：本方案选两库；若坚持单库，需要重写 drizzle 表到独立 schema。
4. **组织成员与工作区角色的权威**：建议 organization 权威、member 投影；需确认产品权限模型。
5. **计费归属**：订阅/额度以 langrouter organization 为准，需移除 multica 云端 billing 入口。
6. **品牌**：未获 waiver 前保留 Multica 标识。
7. **better-auth 升级**：以契约测试锁住 `session/user` 列与 cookie 格式。
8. **认证库故障策略**：fail closed（503）；是否需要只读副本提升可用性。

---

## 12. 与 v1 的差异摘要

| 维度 | v1（桥接） | v2（本方案） |
| --- | --- | --- |
| 身份 | 外部登录 → 桥接签发 JWT | better-auth session 直连校验 |
| 吊销 | 不可吊销（无状态 JWT） | 删 session 行立即生效 |
| 故障面 | 多一次 HTTP 依赖 | 单次索引查询 |
| 密钥 | 两套 | 一套 |
| 多端 | 各自处理 | Web 用 cookie；机器端统一 PAT |
| 数据 | 同一套 multica 表 | 两库分域 + 用户投影 |
| 许可 | 未讨论 | 前置 go/no-go |
