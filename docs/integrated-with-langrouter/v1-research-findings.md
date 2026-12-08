# Multica 接入 Langrouter 生态调研结论（v1）

- 版本：v1
- 日期：2026-11-29
- 范围：评估将 Multica 作为 Langrouter 生态的一个 host（如 `https://workspace.langrouter.ai`）接入，并由 Langrouter `apps/api` 的 better-auth 统一管理用户身份的可行性与改动面。
- 调研对象：本仓库 `multica`，以及 `/Users/mac/projects/ai/langrouter/own/langrouter`。

---

## 一、结论

**可行，而且比“重写认证”轻得多。** 关键原因是 Multica 的认证是无状态的 HS256 JWT，且 Web 端与 Go 后端同源反代部署。不需要改业务层（issue / agent / workspace / CLI / daemon），只需要加一个**身份桥接层**：better-auth 负责“你是谁”，Multica 继续负责“你能访问什么”，由 Multica 自己签发本地 JWT。

但有一个前提必须先明确：**不能直接把 better-auth 的 session 当作 Multica 的 API 凭证**。两者的 cookie 名、token 格式、中间件、CSRF 校验完全不兼容，必须做身份映射。

推荐方案概述：

```
浏览器 → workspace.langrouter.ai (Next.js)
        ├─ 携带 .langrouter.ai 的 better-auth cookie
        └─ 反代到 Multica Go
                └─ 新增 /auth/host/session:
                    1. 读取 better-auth cookie
                    2. 调 Langrouter apps/api /user/me 验证
                    3. findOrCreateUser(email) → 本地 user.id
                    4. 签发 Multica JWT + SetAuthCookies
```

之后所有 Multica 接口、WebSocket、workspace 权限**完全不用改**，因为 `X-User-ID` 仍是本地 `user.id`。

---

## 二、Multica 认证现状（代码依据）

| 维度 | 实现 |
| --- | --- |
| 登录方式 | 邮箱验证码 `POST /auth/send-code`、`POST /auth/verify-code`；Google OAuth `POST /auth/google`（`server/cmd/server/router.go:1707-1710`） |
| 会话 | 无状态 HS256 JWT，claims 为 `sub/email/name/sid/exp/iat`，用 `JWT_SECRET` 签名（`server/internal/handler/auth.go:175`、`server/internal/auth/jwt.go:21`） |
| Cookie | `multica_auth` HttpOnly + 两个 CSRF cookie，SameSite=Strict（`server/internal/auth/cookie.go:21,250`） |
| 中间件 | JWT / PAT(`mul_`) / daemon(`mdt_`) / agent task(`mat_`) / cloud PAT(`mcn_`) → 写入 `X-User-ID`（`server/internal/middleware/auth.go:80-325`） |
| 会话表 | **没有** session 表；登出只清 cookie，token 到 `exp` 前仍有效（`server/internal/auth/session.go:13-35`） |
| 用户/租户 | `"user"(id uuid, email unique)`、`workspace(slug)`、`member(workspace_id,user_id,role)`（`server/migrations/001_init.up.sql:4,14,25`） |
| 工作区选择 | `X-Workspace-Slug` / `X-Workspace-ID` + `member` 校验（`server/internal/middleware/workspace.go:60-170`） |
| 部署 | Next.js 同源反代 `/api` `/auth` `/ws` → Go（`apps/web/next.config.ts:65-110`、`apps/web/proxy.ts:123`）；前端 `apiBaseUrl=""`（`packages/core/platform/core-provider.tsx:142`） |
| 已有跨域能力 | `COOKIE_DOMAIN`、`FRONTEND_ORIGIN`、`CORS_ALLOWED_ORIGINS` 已存在 |

补充：

- Multica **没有密码体系**，只有邮箱验证码和 Google。因此“替换为用户管理”不涉及密码迁移。
- 客户端形态：Web 使用 HttpOnly cookie（`cookieAuth=true`）；Desktop 使用 `localStorage` 中的 bearer token；Mobile 使用 Expo SecureStore 中的 bearer token；CLI/daemon 使用 PAT 等机器凭证。
- WebSocket 同时支持 cookie 握手与首帧 token（`server/internal/realtime/hub.go:702,834,854`）。

---

## 三、Langrouter better-auth 现状

| 维度 | 实现 |
| --- | --- |
| 实例 | Hono + better-auth 1.3.30，`basePath /auth`（`apps/api/src/auth/config.ts:458-500`） |
| 插件 | 仅 `passkey`；**没有** organization / jwt / api-key / sso / oauth-provider |
| 登录方式 | email + password、GitHub / Google 社交登录、passkey；生产环境启用邮箱验证 |
| 表 | `user/session/account/verification/passkey` + 自定义 `organization`、`userOrganization`、`apiKey`（`packages/db/src/schema.ts:42-110,259,313`） |
| Cookie | `crossSubDomainCookies`，生产域 `.langrouter.ai`，30 天 + 5 分钟 cookie cache（`config.ts:460-476`） |
| 下游校验 | **无 JWT/JWKS**；兄弟应用把 cookie 转发给 `apps/api`，调 `/user/me` 或 `auth.api.getSession`（`apps/api/src/routes/index.ts:27`、`apps/ui/src/lib/getUser.ts:12`） |
| 新 host 接入 | 加入 `ORIGIN_URLS`；`COOKIE_DOMAIN=.langrouter.ai` 已就绪；没有独立的 onboarding 文档 |

**关键判断：** better-auth 生态的“统一登录”本质是**同一父域 cookie + 服务端回查**，不是标准 OIDC 协议。这正好适合做桥接，而不是让 Multica 直接实现 OIDC RP。

---

## 四、方案对比

| 方案 | 说明 | 评价 |
| --- | --- | --- |
| **A. 身份桥接（推荐）** | 新增 Go handler，校验 better-auth 身份后映射本地用户并签发 Multica JWT | 改动集中、不影响业务层；可渐进演进 |
| B. 直接信任 better-auth cookie | 改造 Multica 中间件，每个请求远程调 better-auth | 每请求远程依赖，性能/可用性差，还要自己处理 cookie 格式、CSRF、过期；不推荐 |
| C. OIDC 标准化 | Langrouter 加 OAuth provider 插件，Multica 实现 OIDC RP | 最标准，但两端都要新增能力（better-auth 未启用 oauth-provider，Multica 无 OIDC 代码）；工作量最大，不推荐作为第一步 |

---

## 五、改动清单

| 模块 | 改动 | 复杂度 |
| --- | --- | --- |
| Go 新增 handler | `LangrouterSession`：转发 cookie 校验、复用 `findOrCreateUser`（`auth.go:203`）、复用 `issueJWT` / `SetAuthCookies` | 小（约 200 行 + 测试） |
| Go 路由/配置 | 新路由 + 限流；`HOST_AUTH_API_URL`、`HOST_AUTH_MODE`、超时 | 小 |
| Go 迁移 | 可选给 `user` 加 `external_id`（唯一索引，按仓库规则并发建） | 小 |
| Web 登录页 | 未登录跳转 Langrouter 统一登录；或页面加载自动调用 bridge（cookie 已共享） | 小~中 |
| `AuthInitializer` | 401 后跳 host 登录而非本地 OTP | 小 |
| `/api/config` | 暴露 host 登录开关/URL（`server/internal/handler/config.go:30` 现成模式） | 小 |
| Desktop | token 模式不共享浏览器 cookie，需“浏览器授权 → 深链回传 token”，可复用现有 `cli_callback` / desktop handoff（`packages/views/auth/login-page.tsx:67`） | 中 |
| CLI | `multica auth` 已有浏览器回调流程，改为 host 登录后回调（`server/cmd/multica/cmd_auth.go`） | 中 |
| Mobile | bearer token + SecureStore，需要独立的设备授权/PKCE 流程（`apps/mobile/data/auth-store.ts`） | 中~大 |
| 账号/组织映射 | Langrouter org ↔ Multica workspace、角色映射、自动建 workspace/邀请 | **产品决策，不确定性最大** |

机器凭证（`mul_` / `mdt_` / `mat_` / `mcn_`）、daemon、WebSocket 鉴权完全不受影响。

---

## 六、主要风险与需要先拍板的事

1. **本地 user 行必须保留。** 工作区成员、issue、agent 的 FK 都指向 `user.id`，不能只存外部身份。必须定映射策略：**优先 `external_id`**，email 只做首次匹配——否则用户改邮箱或同人多账号会串号。
2. **工作区模型不对齐。** Langrouter 是 organization/project，Multica 是 workspace/member。**每个 org 一个 workspace，还是全站共享一个 workspace？** 这决定了邀请、权限、计费，是最大的产品问题。
3. **登出/吊销是半残的。** Multica JWT 无状态，better-auth 登出吊销不到它；要真正联动需引入 session 表（改动大）。折中：缩短 `AUTH_TOKEN_TTL` + 桥接时定期复查。
4. **SameSite 与跳转。** Multica 自己的 cookie 是 `SameSite=Strict`；`langrouter.ai ↔ workspace.langrouter.ai` 属 same-site，通常可用，但若登录页放到其他域会丢 cookie。
5. **桥接端点安全。** 必须校验 `Origin`、限流，并明确 GET 探测 / POST 交换的语义，避免 cookie 重放和 CSRF。
6. **计费/配额冲突。** Multica 有 seat/billing/entitlement 概念，和 Langrouter 套餐需要对齐或关闭。
7. **不建议的做法**：
   - 让 Go 每个请求远程调 better-auth；
   - 让 Langrouter 直接用 Multica 的 `JWT_SECRET` 签 token；
   - 把 better-auth 表合并进 Multica DB。
   这三条都会把耦合和故障面放大。

---

## 七、建议路线

1. **Web 单点登录桥接**（收益最大、改动最小）：新 handler + 登录跳转 + config。
2. **身份映射强化**：`external_id` + 明确 org→workspace 策略。
3. **Desktop / CLI 设备授权**：复用现有回调机制。
4. **Mobile**：最后做。

整体判断：**值得做，且不需要大改 Multica 核心**；真正的工作量和风险不在“认证技术”，而在**组织/工作区/权限模型如何映射**。建议先只做第 1 步验证闭环，再决定第 2 步的产品模型。
