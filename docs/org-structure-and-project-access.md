# 组织架构与项目访问权限调研

> 调研日期：2026-12-08
> 范围：`server/migrations/` 表结构 + `server/internal/projectaccess/` 访问规则
> 方法：直接阅读迁移文件与项目访问判定代码，结论以当前代码为准

## 结论速览

- **没有 organization / tenant / team 这一层抽象**：迁移中没有 `organization`、`tenant`、`team` 表，也没有 `org_id` / `organization_id` / `tenant_id` 字段，`workspace` 表没有父级外键。
- **`workspace` 就是实际的组织/租户边界**：全局唯一 slug、成员与角色、计费/entitlement 都以 `workspace_id` 为作用域。
- **`project` 只是 workspace 内的资源分组**，不是独立的组织层；`issue.project_id` 可空。
- **个人不是 workspace 的子实体**：`user` 是全局账号，通过 `member` / `project_member` 多对多挂到 workspace / project 上。
- **访问权限并非"workspace 成员即可访问任意项目"**：默认可见性为 `workspace` 时成立；`private` 项目只对 `project_member` 可见；`guest` 角色另有更严格限制。

## 一、组织架构模型

### 1.1 核心层级

```
user（全局账号，email 全局唯一）
  │  member（user ↔ workspace，多对多，带角色）
  ▼
workspace（顶层租户/组织边界，slug 全局唯一）
  │
  ├── project（项目分组，带 visibility）
  │     └── issue（issue.project_id 可空）
  │
  ├── agent（workspace 级一等协作者，可含 owner_id）
  └── squad（workspace 内的协作单元，成员为 member 或 agent）
```

### 1.2 关键表与来源

| 实体 | 说明 | 迁移来源 |
| --- | --- | --- |
| `user` | 全局账号；`email` 全局唯一；是 account 级实体，不隶属 workspace | `001_init.up.sql:5` |
| `workspace` | 顶层边界；`slug` 全局唯一；无 parent 外键 | `001_init.up.sql:15` |
| `member` | user ↔ workspace 关联；角色 `owner/admin/member`，后扩展 `guest` | `001_init.up.sql:26`、`699_member_guest_role.up.sql` |
| `project` | workspace 内的项目分组；`visibility` 默认 `workspace` | `034_projects.up.sql:2`、`630_project_visibility.up.sql` |
| `project_member` | 项目级成员白名单，仅在 private 项目下生效 | `631_project_member.up.sql` |
| `squad` | workspace 内由 member / agent 组成的协作单元，可被 @提及或指派；**不是隶属层级** | `084_squad.up.sql:2` |
| `agent` | workspace 级协作者，不是某个 user 的私有子实体 | `001_init.up.sql:36` |

### 1.3 为什么说 workspace 承担了"组织"角色

- 成员与角色（`member.role`）以 workspace 为作用域。
- 计费/配额类数据以 `workspace_id` 归属，例如 `entitlement_limit_overage`（`679_entitlement_limit_overage.up.sql:15`）。
- `workspace.slug` 全局唯一，是路由与请求头（`X-Workspace-ID`）选择工作区的依据。

因此，从建模角度看：**workspace ≈ 组织/租户，project ≈ 组织内的项目分组，往下才是 issue 等资源；不存在"组织 → 子组织 → 个人"这样的多级组织树。**

### 1.4 关于"个人"的澄清

- `user` 不是 workspace 的子实体，而是全局账号，可同时属于多个 workspace。
- "个人与 workspace 的关系"由 `member` 表达；"个人与私有项目的关系"由 `project_member` 表达。
- `agent` 也是 workspace 级实体，可与人类成员并列参与协作（指派、@提及等）。

## 二、项目访问权限规则

规则集中在 `server/internal/projectaccess/projectaccess.go`，包注释（第 1–20 行）即权威定义；handler、task service、realtime fanout 都调用它，不各自重推。

### 2.1 项目可见性

`project.visibility` 只有两个合法值（`projectaccess.go:32-37`，`ValidVisibility`）：

| 可见性 | 谁能看到项目及其 issue |
| --- | --- |
| `workspace`（默认） | workspace 内**所有成员**；以及不属于任何项目的 issue |
| `private` | **仅** `project_member` 表中有记录的用户，**没有角色例外** |

要点：

- **workspace 角色本身不授予 private 项目可见性**。即便是 `owner` / `admin`，若不是该项目的 `project_member`，也看不到（`projectaccess.go:5-9`，MUL-9284 收紧；`630_project_visibility.up.sql` 注释里"plus workspace owners/admins"的说法已被代码取代，以代码为准）。
- issue 的可见性继承其所属 project（`projectaccess.go:9`）。
- `project_member` 对 `workspace` 可见项目也会保留记录，但只在切回 `private` 时才起作用（`631_project_member.up.sql` 注释）。

### 2.2 guest 角色

`guest`（MUL-9420）规则更严（`projectaccess.go:11-14, 140-150`）：

- 无论项目可见性如何，**只看到他作为 `project_member` 的项目**。
- **看不到任何"无项目"的内容**：`NoProject` 哨兵值（nil UUID）被加入其 hidden 集合，使 `COALESCE(project_id, NoProject)` 统一隐藏无项目行。

### 2.3 agent 运行的访问边界

agent 发起的运行不是"agent 自己"在访问，而是由两个人类身份共同界定（`projectaccess.RunPrincipals`，`projectaccess.go:218-224`）：

- 触发该任务的人（`originator_user_id`，缺失时回退到 `accountable_user_id`）；
- agent 的 owner。

**两者都能看到某个 private 项目时，该运行才可见该项目**（与 principals 取交集）。没有有效 principal 时，看不到任何 private 项目。

### 2.4 隐藏机制与错误语义

- 访问判定不是"允许/拒绝"，而是计算一个 **hidden project 集合**；SQL 层通过 `hidden_project_ids` 参数统一过滤（`Hidden.Param()`），内存层通过 `CanSeeProject` / `CanSeeProjects` 过滤。
- 对不可见对象返回 **404（不存在），而不是 403**，避免泄露其存在性（`project_access.go:90-93`）。
- 无法解析访问权限时**失败关闭**（fail closed），返回 500（`requestHiddenProjects`）。

## 三、常见误区

| 误区 | 实际情况 |
| --- | --- |
| "项目只有 workspace/project 一层，下面就是个人" | `user` 是全局账号，不是 workspace 的子层；`project` 是分组层，不是组织层 |
| "存在 organization 抽象" | 不存在；`workspace` 承担组织/租户角色 |
| "workspace 成员可访问任意项目" | 仅对默认 `workspace` 可见性成立；`private` 项目按 `project_member` 白名单，`guest` 更严 |
| "owner/admin 能看所有 private 项目" | 不能；角色不授予 private 项目可见性（MUL-9284） |
| "被隐藏的项目会返回 403" | 返回 404，隐藏与不存在不可区分 |

## 四、关键代码索引

- `server/internal/projectaccess/projectaccess.go`：访问规则唯一来源（可见性常量、guest、principals、hidden 集合）。
- `server/internal/handler/project_access.go`：handler 层封装与 404/500 语义。
- `server/migrations/001_init.up.sql`：`user` / `workspace` / `member` / `agent` / `issue` 基础表。
- `server/migrations/034_projects.up.sql`：`project` 表及 `issue.project_id`。
- `server/migrations/630_project_visibility.up.sql`：`project.visibility` 列。
- `server/migrations/631_project_member.up.sql`：`project_member` 白名单。
- `server/migrations/699_member_guest_role.up.sql`：`guest` 角色。
- `server/migrations/084_squad.up.sql`：`squad` / `squad_member`。
- `server/migrations/679_entitlement_limit_overage.up.sql`：entitlement 的 workspace 作用域示例。
