# Issue 附件与 Agent 执行：图片 / docx 可达性分析

- 日期：2026-12-09
- 范围：issue description 或 comment 中上传的附件（图片、docx 等办公文档）在执行该 issue 的 agent 侧如何拿到
- 结论代码依据：本地 daemon 路径为主，附带 `claude_managed` / OMA 云 runtime 的差异

## 1. 结论

| 执行方式 | 附件是否会自动进入模型上下文 | agent 能否拿到 | 图片能否直接看 | docx 能否直接读 |
| --- | --- | --- | --- | --- |
| 本地 Claude Code（daemon 启动 `claude` CLI） | 否 | 能，通过 `multica attachment download <id>` | 能（`Read` 工具支持图片） | 不能直接读，需解压/转换 |
| Claude Managed Runtime（`claude_managed`） | — | 否，遇到 issue 附件直接报错拒绝 | — | — |
| OMA Managed Runtime（`oma_cloud`） | 是 | 能，bridge 自动下载并挂载 | 能（作为 image block） | 作为挂载文件，仍需自行解析 |

关键点：本地 Claude Code 分支**不会**把附件预先复制进 workdir，也不会把图片作为消息内容注入共享给模型；附件只以 issue JSON 元数据和 markdown 链接的形式出现，agent 需要按运行时 brief 的指示主动调用 CLI 下载。

## 2. 本地 Claude Code agent

### 2.1 任务 prompt 只给出 issue ID

issue 分配任务的 prompt 要求 agent 用 CLI 读取 issue：

> Read the issue with `multica issue get <id> --output json` and scan comment
> threads with `multica issue comment list <id> --roots-only --summary
> --compact --output json` ...

- `server/internal/daemon/prompt.go:395-413`（普通 issue 任务）
- `server/internal/daemon/prompt.go:362-378`（wakeup 任务）

prompt 本身不内联附件内容。

### 2.2 `multica issue get` 返回附件元数据

`GET /api/issues/{id}` 响应中的 `attachments[]` 同时覆盖 description 附件和 comment 附件：

- 查询：`server/internal/handler/issue.go:2723-2737`
- `ListAttachmentsByIssue`：`server/pkg/db/queries/attachment.sql:30-33`
- comment 附件绑定时会写入 `issue_id`（`LinkAttachmentsToComment`，`attachment.sql:87-93`），因此 comment 附件也会出现在 issue 的附件列表里
- 字段定义：`server/internal/handler/file.go:57-120`
  - `id`、`filename`、`content_type`、`size_bytes`
  - `download_url`：本次响应可用的下载地址，可能带签名/短时效
  - `markdown_url`：可持久化的 URL；默认私有部署下是鉴权路径，不是裸对象存储地址

`multica issue comment list` 的单条评论 JSON 里也有 `attachments`（`server/internal/handler/comment.go:61,145`）。

注意：description / comment 正文中的 `![name](markdown_url)`、`!file[name](markdown_url)` 只是引用。默认部署下这些 URL 需要认证，直接 `curl` / `WebFetch` 会失败。

### 2.3 运行时 brief 明确要求用 CLI 下载

issue 类型任务的运行时 brief（写入 `CLAUDE.md`）包含 `## Attachments` 小节：

> Fetch issue/comment attachments via the authenticated CLI
> (`multica attachment --help`); never open Multica resource URLs directly.

- 生成：`server/internal/daemon/execenv/runtime_config_sections.go:979-988`
- 注入条件：仅 `kindIssue`（`runtime_config_sections.go:1245-1248`）

brief 同时提醒：下载得到的文件落在 agent 自己的 workdir，是私有副本，不能把该本地路径当作读者可打开的链接对外输出。

### 2.4 `multica attachment download`

- 命令定义：`server/cmd/multica/cmd_attachment.go:21-33`
- 实现：先 `GET /api/attachments/{id}` 拿签名 `download_url`，再下载并写入 `-o` 指定目录（默认当前目录），最后输出绝对路径（`cmd_attachment.go:135-195`）
- CLI 请求会声明 `stable_attachment_urls` capability，批量响应里返回稳定的 `/api/attachments/{id}/download` 路径而不是长签名 URL（`server/internal/cli/client.go:233-244`）

因此 agent 的标准流程是：

```bash
multica issue get <issue-id> --output json     # 看到 attachments[].id / filename / content_type
multica attachment download <attachment-id> -o ./attachments
```

### 2.5 下载之后

- 图片（png/jpeg/webp/gif 等）：Claude Code 的 `Read` 工具可直接读取并作为多模态内容查看。
- docx：下载本身没问题，但 `Read` 不支持解析 `.docx`（二进制 zip）。agent 需要用环境里的工具自行提取，例如：
  - `unzip -p file.docx word/document.xml`
  - `python-docx`
  - `pandoc file.docx -t markdown`
  - LibreOffice headless 转换
  如果环境里没有这些工具，agent 只能拿到文件、读不出正文。
- 图片的像素/大小限制来自上传侧，不是本地下载路径；下载命令本身不重编码。

### 2.6 行为边界

- agent 如果忽略 brief、没有执行 `attachment download`，它就只能看到文件名、大小、类型和正文中的链接，拿不到像素或文档正文。
- 上传并被成功绑定到 issue/comment 的文件都能通过 `attachment download` 获取；上传后未绑定（草稿）的文件不在 issue 附件列表中。

## 3. 云 runtime 的差异

### 3.1 OMA Managed Runtime（`oma_cloud`）

issue 任务走 `claudemanagedruntime` 的 OMA bridge 时，附件是自动处理的：

- `attachIssueFiles`：`server/internal/claudemanagedruntime/attachments.go:61-73`
- `attachFiles`：下载附件 → 上传到 provider → 图片作为 `image` block，其他文件挂载到 `/mnt/session/uploads/<taskID>/<filename>`，失败/超限时在 prompt 中标注 `not available in this session`（`attachments.go:84-145`）
- prompt 中逐条列出 `Issue attachments:` 与挂载路径（`server/internal/claudemanagedruntime/prompt.go:78-103`）
- 单文件上限 5 MB（`attachments.go:19-24`）

docx 在这里只是被挂载为普通文件，模型仍然需要自己解析。

### 3.2 Claude Managed Runtime（`claude_managed`）

`ClaudeProfile()` 没有开启 `IssueAttachments`（`server/internal/claudemanagedruntime/profile.go:36-48`），因此当 issue 带附件时 bridge 会直接返回错误：

> issue attachments are not supported by the ... bridge

- 校验：`prompt.go:86-88`
- 只有 OMA profile 在 `normalizeProfile` 中打开 `IssueAttachments = true`（`profile.go:72-87`）

也就是说：`claude_managed` 不是"能拿到但不给"，而是带附件的 issue 会拒绝执行。

## 4. 对使用者/实现的启示

1. 依赖本地 Claude Code 处理 issue 附件时，不要假设附件已在本机；确认 agent 的 brief 未被裁剪、CLI 可用，并让 agent 先 `issue get` 再 `attachment download`。
2. 对 docx 一类文档，能否真正理解内容取决于 agent 环境里是否有解析工具；只下载不转换等于没读到正文。
3. 不要把 `markdown_url` 当作可公开访问的下载地址；需要认证的部署必须走 `multica` CLI。
4. 若要实现"附件自动送达"的行为，可参考 OMA bridge 的 `attachIssueFiles`/`attachFiles` 模式；本地 daemon 目前刻意不复制附件，只提供 CLI 获取路径。
