# Gitea 接入 Multica：GitHub/VCS 集成与 system webhook 可行性分析

- 日期：2026-12-09
- 范围：self-hosted Multica 的 GitHub App 集成与 self-hosted VCS 集成（Forgejo / Gitea / GitLab）
- 用途：评估「公司内网使用 Gitea，通过 PR 自动关联 issue」的接入方式，以及能否用一条 Gitea system webhook 服务多个 workspace
- 相关代码：`server/cmd/server/router.go`、`server/internal/handler/github.go`、`server/internal/handler/vcs.go`、`server/internal/handler/vcs_webhook.go`、`server/internal/integrations/vcs/forgejo.go`
- 外部文档：<https://multica.ai/docs/github-integration>、<https://multica.ai/docs/vcs-integration>

## 1. 结论

- Self-hosted Multica 可以**同时**支持 GitHub 与 Gitea：GitHub 走独立的 GitHub App 集成，Gitea/Forgejo/GitLab 走 self-hosted VCS 集成，两者并行，一个 workspace 还可以连接多个 VCS 实例。
- PR/MR 自动关联 issue 的规则两套集成一致：identifier 出现在分支名或 PR 标题中，或在 body 中紧跟 `Closes` / `Fixes` / `Resolves`。
- Gitea 有管理员级 **system webhook**，所以不必每个仓库配一次；但每个 Multica workspace 仍需各自的 webhook。
- GitLab 的 System Hook 在 Multica 中同样是「实例级 scope + 每个 workspace 一条」，不是「全实例一条、由服务端分发到多个 workspace」。
- 在 Multica 服务端增加「按 workspace 已连接仓库过滤事件」**只能减少噪音**，不能把 webhook 数量降到 1：一条 webhook 只有一个 URL 和一个 secret，而 URL 中的 connection id 决定了事件只能投递给一个 workspace。
- 「整个 Gitea 实例只配一条 webhook」的 fan-out 端点 + 部署级验签 secret 已在本仓库实现，见第 6 节。
- fan-out 可以同时覆盖 PR 和 CI status，但 CI 有额外前提：Gitea 需 1.23+，且需要扩展 status 解析以取得仓库信息；GitLab System Hook 不投递 pipeline 事件，无法用同样方式分发 CI。

## 2. 两套集成的关系

| 项目 | GitHub 集成 | Self-hosted VCS 集成 |
| --- | --- | --- |
| 支持对象 | GitHub.com / GitHub Enterprise App | Forgejo、Gitea、GitLab |
| 可用范围 | Cloud 与 self-host 均可用 | 仅 self-host（`MULTICA_VCS_INTEGRATION_ENABLED=true`） |
| 凭证模型 | GitHub App installation，可挂多个账号/组织 | 每个 workspace 存实例 URL + access token；每个连接独立 webhook secret |
| 加密要求 | App 私钥 / webhook secret | `MULTICA_VCS_SECRET_KEY`（base64 32 字节） |
| 并行 | 是 | 是；文档明确与 GitHub "run alongside" |
| 权限 | 只读（不推代码、不评论、不设 status check） | 只读 |

注意：

- `MULTICA_VCS_INTEGRATION_ENABLED` 决定功能是否展示；`MULTICA_VCS_SECRET_KEY` 决定能否加解密凭证。两者缺一，Settings → Code 的入口不可用。
- Multica Cloud 不提供 self-hosted VCS 入口。

## 3. PR 自动关联 issue 的规则

两套集成共用同一套匹配与完成逻辑（`reconcileAutoLinks`、`maybeAutoCompleteIssue`）：

1. issue identifier 出现在**分支名或 PR 标题**中（大小写不敏感，仅当前 workspace 前缀），例如 `mul-123-fix-login`、`MUL-123 Fix login`。
2. 或出现在 **PR body** 中且紧跟 closing keyword：`Closes` / `Fixes` / `Resolves`。正则要求 keyword 与 identifier 相邻：
   `(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[:\s]+([a-z][a-z0-9]{0,9})-(\d+)\b`
   （`server/internal/handler/github.go:1285-1287`）
3. 不算关联：body 里的裸提及（如 "Related to MUL-123"）、commit message、PR 评论。
4. 一个 PR 可关联多个 issue；也可手动粘贴 PR URL 到 issue 的 Pull requests 区块。
5. 若多个已连接 workspace 共享同一前缀且该 identifier 都命中，GitHub 路径会全部跳过，避免误关 issue。VCS 连接属于唯一 workspace，不存在这个歧义。
6. 所有关联 PR 合并后，issue 移到 workspace 配置的状态（默认 `Done`）。

## 4. 关键端点

### 4.1 GitHub（不需要 Multica 登录态）

`server/cmd/server/router.go:1781-1782` 挂在认证分组之外：

| URL | Handler | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `GET /api/github/setup` | `GitHubSetupCallback`（`github.go:483`） | 签名 `state` + 用户 OAuth `code` | GitHub App 安装/重装后的浏览器回调；完成后 302 到 `FRONTEND_ORIGIN/<slug>/settings?tab=code` |
| `POST /api/webhooks/github` | `HandleGitHubWebhook`（`github.go:1289`） | `X-Hub-Signature-256` HMAC | secret 来自 `GITHUB_WEBHOOK_SECRET`；为空时直接 404 |

`<api-host>` 是后端 API 域名，不是 Web 前端域名。Callback URL 需要在 GitHub App 设置里单独修改。

### 4.2 Self-hosted VCS

```go
// server/cmd/server/router.go:1791
r.Post("/api/webhooks/vcs/{connectionId}", h.HandleVCSWebhook)
```

- URL 中的 `connectionId` 选中 workspace、provider 和用于解密 secret 的密钥。
- 鉴权按 provider 的签名方案：Forgejo/Gitea 用 `X-Gitea-Signature`（裸 hex HMAC-SHA256，`forgejo.go:49-65`）；GitLab 用 `X-Gitlab-Token`。
- 因此 **Gitea 的 webhook URL 不是** `/api/webhooks/github`，必须从 Settings → Code 连接成功后显示的 URL 复制。
- `MULTICA_PUBLIC_URL` 未设置时只显示 path，需要自行拼 origin。

## 5. Gitea system webhook 可行吗？

### 5.1 Gitea 侧能力

Gitea 支持三级 webhook：

- 仓库级：`/:owner/:repo/settings/hooks`
- 组织级：覆盖该组织下所有仓库
- 系统级（管理员后台 / `GET /api/v1/admin/hooks?type=system`）：覆盖实例所有仓库

所以「不必每个仓库配一次」是成立的：至少可以降到每个 Multica workspace 一条。

### 5.2 Multica 代码现状

system hook 的专门处理只针对 GitLab：

```go
// server/internal/handler/vcs_webhook.go:143
systemHook := conn.Provider == string(vcs.KindGitLab) && r.Header.Get("X-Gitlab-Event") == "System Hook"
```

只有 `systemHook == true` 时才会走仓库过滤（`vcs_webhook.go:154-181`）：

- `systemHookRepoAllowed(ws.Repos, ...)`：仓库必须出现在该 workspace 的 Settings → Code → Repositories 列表中，且 instance URL 匹配；
- 若 provider 实现 `RepositoryAccessChecker`，再校验连接 token 对该仓库可读（GitLab 与 Gitea/Forgejo 均已实现，`gitlab.go:248-251`、`forgejo.go`）。

Gitea/Forgejo 的 system webhook 会被当作普通 PR 事件处理：

- `EventKind` 只看 `X-Gitea-Event` / `X-GitHub-Event`（`forgejo.go:32-45`），没有 system/repo 之分；
- **没有**仓库白名单过滤，实例上所有仓库的 PR 都会被 upsert 进该 workspace 的 `vcs_pull_requests` 并广播 `pull_request.updated`（`vcs_webhook.go:283-390`）。

不会造成跨 workspace 误关联 issue（`reconcileAutoLinks` 按 connection 所属 workspace 匹配标识符），但会有：

- DB 中堆积与 workspace 无关的 PR 记录；
- 事件量与实例规模成正比，大实例上明显更吵的广播。

### 5.3 为什么「加过滤」不能减少 webhook 数量

- 每个 connection 的 webhook URL 是 `/api/webhooks/vcs/{connectionId}`，secret 是连接时随机生成、每连接独立的（`vcs.go:212-226`、`vcs_webhook.go:132-141`）。
- 一个 connection 属于且仅属于一个 workspace（见 `vcs_webhook.go:348-349` 注释）。
- 一条 webhook 只有一组 Target URL + Secret，因此只能投递给一个 connection = 一个 workspace。

过滤代码决定的是「**要不要处理**」，URL 决定的是「**发给谁**」。所以 N 个 workspace 仍需 N 条 system webhook；数量从 `workspace 数 × 仓库数` 降到 `workspace 数`，不会是 1。

### 5.4 过滤代码在 Gitea 上的额外障碍

GitLab 能识别 system hook 是因为 `X-Gitlab-Event: System Hook`。Gitea/Forgejo 的 system webhook 与仓库 webhook 使用相同的 `X-Gitea-Event: pull_request` 头，服务端无法区分来源。

因此不能无脑复用 `systemHookRepoAllowed`：现有 Gitea 用户使用仓库级 hook，且不要求在 Settings → Code → Repositories 登记仓库；直接加白名单会让这些链路中断。安全做法二选一：

1. 在 connection 上增加「system webhook 模式」标记（连接表单复选项），仅该模式下按 workspace 仓库列表过滤，并为 Gitea adapter 补上 `RepositoryAccessChecker`（例如校验 `GET /api/v1/repos/{owner}/{name}`）。
2. 新增专用路由，见下一节。

### 5.5 GitLab System Hook 已经做到了什么

常有人把「支持 System Hook」理解成「全实例只配一条、由 Multica 分发给所有 workspace」。实际不是：

- System Hook 仍然填某个 connection 的 URL 和该连接的 secret（GitLab `Secret token` 逐字比对，`gitlab.go:50-56`）；一条投递只通过一个连接的验签。
- 命中后的 mirror 始终使用 `conn.WorkspaceID`（`vcs_webhook.go:283-390`），只写入这一个 workspace。
- 因此 N 个 workspace 仍需在 GitLab 管理员区建 N 条 System Hook（GitLab 允许多条）。官方文档的措辞是避免**每个项目**建 hook（`vcs-integration.mdx:102`），不是全实例一条。
- System Hook 只投递 MR 事件，不投递 Pipeline 事件（`gitlab.go:30-45` 也只把 System Hook 中的 `merge_request` 识别为 PR 事件）；CI 状态仍需 project/group 的 pipeline webhook。

GitLab 这条路线相比 Gitea 现状多出的能力，正是要做「Gitea system webhook + 过滤」时需要补的三项：

1. 通过 `X-Gitlab-Event: System Hook` 识别来源；
2. `systemHookRepoAllowed` 按 workspace 仓库列表过滤（`vcs_webhook.go:232-257`）；
3. token 可读性检查（`RepositoryReadable`，`gitlab.go:248-251`）。

补齐后 webhook 数量仍然是每 workspace 一条。

## 6. 单条 webhook 的 fan-out 设计（已实现）

本仓库已实现 fan-out，融合了下面的设计与 6.1 的 CI 处理：

1. 新增部署级端点，例如 `POST /api/webhooks/vcs/system/{provider}`；
2. 使用部署级 secret（env，例如 `MULTICA_VCS_SYSTEM_HOOK_SECRET`）验签——各 connection 的 secret 不同，一条投递不可能同时匹配多个连接级 secret；
3. 解析 repo owner/name 后，查找同 provider、同 instance URL 的所有 connection，逐个按 workspace 仓库列表过滤，命中的才 mirror；
4. 需要新的查询（如 `ListVCSConnectionsByProviderAndInstance`），并明确「同一仓库属于多个 workspace」时的语义：会镜像多份；issue 关联仍各自 workspace 内，不会误关。

实际实现：

- 路由：`POST /api/webhooks/vcs/system/{provider}`；环境变量 `MULTICA_VCS_SYSTEM_WEBHOOK_SECRET`（为空时端点 404，UI 不显示）。
- 查询：`ListVCSConnectionsByProviderWithRepos` 一次取得同 provider 族（`vcsFanoutProviderKinds`，forgejo/gitea 互通，因为两者 wire-identical 且连接表单无法验证实例真实类型）的连接和 workspace repos。
- 过滤：`systemHookRepoAllowed`（原 GitLab 逻辑泛化）+ 各连接的 `RepositoryReadable`（Gitea 实现 `GET /api/v1/repos/{owner}/{repo}`）。
- 分发：复用 `mirrorVCSPullRequest` / `mirrorVCSCIStatus`；同一仓库被多个 workspace 登记时分别镜像。
- CI：`CIStatusEvent` 增加 `RepoOwner`/`RepoName`，Gitea status 事件解析 repository；缺失仓库标识时跳过（避免按 sha 跨仓库混状态）。
- UI：Settings → Code 按已连接 provider 渲染可直接粘贴的 URL（无连接时回退显示 `{provider}` 模板）与 `MULTICA_VCS_SYSTEM_WEBHOOK_SECRET` 提示。
- 信任域：secret 为全部署共享，投递仅按仓库路径匹配、不校验事件来源实例；文档已写明只应配置在受控实例上、避免同 provider 双实例共用。
- 响应：成功 `202`；验签失败 `401`；仓库可读性查询出错 `503`（让提供方重试，镜像幂等）。

代价仍然存在：

- 一个全实例共享 secret 的爆炸半径变大；
- 连接级 secret 轮换语义对 fan-out 不适用；
- system hook 的处理逻辑不能只是「加一层过滤」，而是分发模型变化。

### 6.1 CI status 能否一起 fan-out

Multica 侧已具备复用条件：

- `EventKind` 识别 `status` → `EventCIStatus`（`forgejo.go:32-45`）；
- `mirrorVCSCIStatus` 以 `(connection_id, sha)` 写入 commit status，再按 `head_sha` 找关联 issue 并广播（`vcs_webhook.go:392-427`）。

镜像逻辑不关心事件来自仓库 hook 还是 system hook，所以共享端点只需把 `status` 事件路由到命中的 connection 即可。

Gitea 侧取决于版本：

- 历史上 system webhook 收不到 commit status 事件（go-gitea/gitea#18852）。
- Gitea **1.23.0**（PR #27151）新增专门的 commit status webhook 事件，维护者确认 system webhook 也会触发。
- 更老的实例上 system hook 可能没有 `status` 事件，CI 仍需仓库/组织级 hook。部署前应在实例的 admin system hook 事件列表中确认。

路由需要补一项解析：Gitea 的 `status` payload 带 `repository` 和 `commit`，但 Multica 当前的 `fjStatusPayload` 只取 `sha/context/state`（`forgejo.go:138-168`）。做 fan-out 时必须扩展解析器读出 repo owner/name，与 PR 一样先做仓库匹配，否则只能：

- 广播给同实例所有 connection，让各自按 sha 匹配——能用，但每个 workspace 都会写一行状态，且同一 sha 出现在多个仓库时状态会混；
- 或放弃 CI 的仓库过滤，只做 sha 匹配。

GitLab 差异：System Hook 不投递 Pipeline 事件，所以同样的共享端点方案对 GitLab 的 CI 无效，仍需 project/group 的 pipeline webhook。

容量注意：`status` 事件频率远高于 PR（每个 commit × 每个 context 一次）。fan-out 到多个 workspace 时先按仓库过滤剪枝；写入最好走异步队列，而不是在请求内串行处理——PR 路径已有 5 秒 lookup 预算（`vcsWebhookLookupBudget`，`vcs_webhook.go:199`），多 workspace 会放大超时风险。

## 7. 不改核心代码的替代方案：relay

Gitea 只配一条 system webhook 指向自建 relay；relay 按仓库匹配后，用各 connection 的 secret 重新计算 `X-Gitea-Signature`（`HMAC-SHA256(body, secret)`），转发到各自的 `/api/webhooks/vcs/{id}`。

- 优点：不需要修改 Multica，Gitea 侧只有一条配置。
- 缺点：relay 必须持有所有 workspace 的 webhook secret，需要自己运维和做密钥管理。

## 8. 建议

| 场景 | 建议 |
| --- | --- |
| 仓库数量少 | 仓库级或组织级 webhook，最干净，与现有文档一致 |
| 每个 workspace 大致对应一个 Gitea org | 组织级 webhook，一个 workspace 一条 |
| 仓库多、能接受无关 PR 进入 DB | Gitea system webhook（每个 workspace 一条），功能可用但有噪音 |
| 希望减少噪音 | 实现连接级「system webhook 模式」+ 仓库白名单（复用并泛化 `systemHookRepoAllowed`），仍需每 workspace 一条 |
| 希望实例级只配一条 | 使用已实现的 fan-out 端点 + `MULTICA_VCS_SYSTEM_WEBHOOK_SECRET`，或部署 relay |
| 希望 PR + CI 都 fan-out | Gitea 1.23+：扩展 status 解析并按仓库路由，PR 与 CI 共用共享端点；GitLab System Hook 不投递 pipeline 事件，CI 仍用 project/group hook |

## 9. 代码索引

| 位置 | 内容 |
| --- | --- |
| `server/cmd/server/router.go:1781-1782` | GitHub setup 回调与 webhook 路由（认证分组外） |
| `server/cmd/server/router.go:1791` | VCS webhook 路由 |
| `server/internal/handler/github.go:483` | `GitHubSetupCallback` |
| `server/internal/handler/github.go:1289` | `HandleGitHubWebhook`，验签与事件分发 |
| `server/internal/handler/github.go:1285-1287` | closing keyword 正则 |
| `server/internal/handler/vcs.go:160-253` | `ConnectVCS`：校验 token、生成连接级 webhook secret |
| `server/internal/handler/vcs.go:48-67` | webhook path / URL 构造 |
| `server/internal/handler/vcs_webhook.go:90-195` | `HandleVCSWebhook`，含 GitLab system hook 分支 |
| `server/internal/handler/vcs_fanout.go` | `HandleVCSSystemWebhook`，实例级 webhook 分发 |
| `server/internal/handler/vcs_webhook.go:196-199` | `vcsWebhookLookupBudget`（5 秒） |
| `server/internal/handler/vcs_webhook.go:232-257` | `systemHookRepoAllowed` |
| `server/internal/handler/vcs_webhook.go:283-390` | `mirrorVCSPullRequest`，自动关联与完成 |
| `server/internal/handler/vcs_webhook.go:392-427` | `mirrorVCSCIStatus`，按 `(connection_id, sha)` 写入 |
| `server/internal/integrations/vcs/forgejo.go:32-45` | Gitea/Forgejo 事件类型识别 |
| `server/internal/integrations/vcs/forgejo.go:49-65` | `X-Gitea-Signature` 验签 |
| `server/internal/integrations/vcs/forgejo.go:145-200` | `ParseCIStatus`（解析 repository 供 fan-out 路由） |
| `server/internal/integrations/vcs/gitlab.go:30-45` | GitLab 事件识别；System Hook 只认 `merge_request` |
| `server/internal/integrations/vcs/gitlab.go:50-56` | `X-Gitlab-Token` 逐字比对 |
| `server/internal/integrations/vcs/gitlab.go:248-251` | `RepositoryReadable` |
| `apps/docs/content/docs/vcs-integration.mdx:76-104` | 官方 webhook 注册与 System Hook 说明（各语言版本同步） |

## 10. 与 GitHub 集成的体验对比（2026-12-09）

fan-out 落地后，issue 跟踪的主链路两边体验一致：identifier 自动关联、closing keyword、合并后流转、diff 统计、手动粘贴 PR URL 关联、CI checks 计数、乱序事件幂等，全部共用同一套代码。

本轮补齐的两个展示差异：

- **冲突指示**：migration 788 为 `vcs_pull_request` 增加 `mergeable` 列（`mergeable` / `conflicting` / NULL 未决），Gitea 取 `pull_request.mergeable`（三态，null 表示未决），GitLab 取 `object_attributes.merge_status`（`can_be_merged` / `cannot_be_merged` / `unchecked`）。事件缺失该字段时 upsert 保留旧值（`vcs.sql` 的 CASE 守卫），响应映射到共享 API 的 `mergeable` 字段，卡片由 `deriveMergeStatus` 渲染 "Has merge conflicts"。
- **失败检查名称**：`ListVCSPullRequestsByIssue` 以 `array_agg FILTER (WHERE state='failed')` 聚合失败 context，填入 `failed_check_names`；卡片失败时列出具体检查名（`deriveChecksStatus` 的 `failed > 0` 路径已支持）。

仍然存在的差异：

1. GitHub 有 `merge_state_status`（clean/blocked/behind 等，来自 GraphQL 快照）；VCS 只有冲突与否。"Ready to merge" 仅从 `clean` 断言，VCS 卡片不会误显示 ready。
2. GitHub 侧 CI 事件只是触发器、会重拉权威快照；VCS 纯事件驱动，漏投递期间短暂不同步（幂等 upsert + 503 促重试兜底），无主动校正通道。
3. GitHub 有 repo picker（"pick from GitHub"）；VCS 仓库需手动登记 URL。
4. 接入方式：GitHub App 一键安装授权 vs token + system webhook 手工配置。
5. checks bar 依赖 CI 系统向 provider 写 commit status（Gitea Actions 原生支持）。
