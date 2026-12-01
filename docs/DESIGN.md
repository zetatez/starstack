# StarStack — 本地私有云盘设计文档

一个自托管、多用户、简洁实用、高性能的本地私有云盘。后端 Go，前端 SPA，Docker 一键部署，宿主机目录通过 volume 挂载为共享盘。

## 0. 实现状态：规划 vs 已实现

> **本文是目标设计，不是当前实现的完整描述。** 状态以仓库当前代码为准（核对日期 2026-12-01）：**已实现** = 代码中存在并已接线；**部分实现** = 主路径可用但设计中部分能力缺失；**规划中，未实现** = 仅有设计描述，代码中不存在。

| 能力 | 章节 | 状态 | 代码依据 / 说明 |
|------|------|------|-----------------|
| 多用户、JWT、RefreshToken 轮换、bcrypt | §4.1 | 已实现 | `internal/auth`、`internal/store`（`sessions`） |
| chi 路由、SQLite WAL、Range 下载、多选打包 zip | §2 §3 §6 | 已实现 | `internal/api`、`internal/store`、`internal/fsops` |
| 图片缩略图（ffmpeg 快路径 + Go 解码、EXIF 方向、内存 LRU + 磁盘缓存） | §7.1 §7.3 | 已实现 | `internal/preview`（`thumb.go`、`fastthumb.go`） |
| 视频/音频/PDF/文本内联预览（HTML5 + Range 流式） | §7.1 | 已实现 | `handlePreviewRaw`；文本为纯文本，无代码高亮/截断 |
| 视频 HLS 转码与切片播放 | §3 §4.2 §7.1 §7.3 | 规划中，未实现 | 无 ffmpeg 转码/HLS 路由；ffmpeg 仅用于生成缩略图 |
| Office→PDF 预览（LibreOffice headless） | §7.1 §7.3 | 规划中，未实现 | 镜像未安装 LibreOffice，无转换代码 |
| Markdown 渲染 | §4.2 §7.1 | 规划中，未实现 | `.md` 按纯文本展示 |
| 上传断点续传 / 可恢复上传 | §3 §4.2 §6 | 规划中，未实现 | 上传为单次 multipart 流式落盘；仅下载支持 Range |
| 上传并发限流、请求限流 | §6 | 规划中，未实现 | 无请求限流中间件；前端上传串行发送 |
| 列表接口分页/游标 | §6 | 规划中，未实现 | `/api/fs/list` 一次返回整目录（前端虚拟滚动） |
| `files` 表（路径树元数据） | §5 | 规划中，未实现 | 实际表为 `users/sessions/shares/trash`；文件按 `scope + 相对路径` 直接寻址 |
| `storage_quota_bytes` / 用户配额 | §5 §11 §12 | 规划中，未实现 | `users` 表无配额列，无配额校验 |
| `system_config` 表 | §5 | 规划中，未实现 | 无该表；运行时配置仅来自环境变量 |
| `config.yaml` 配置文件 | §12 | 规划中，未实现 | 仅环境变量（`internal/config`），无 YAML 加载 |
| `lumberjack` 文件日志轮转 | §3 §12 §13 | 规划中，未实现 | `slog` JSON 只写 stdout；`LOG_FILE` 已解析但未使用 |
| TanStack Query / Zustand | §3 | 规划中，未实现 | `web/package.json` 仅 React；状态用 `useState` + 手写 `fetch` |
| Shadcn/ui + Tailwind | §3 | 规划中，未实现 | 自写 CSS（`web/src/app.css`），无 Tailwind 依赖 |
| `@tanstack/react-virtual` | §3 | 部分实现 | 自写虚拟列表/网格（`web/src/App.tsx`），未引入该库 |
| 上传内容校验（md5/sha256） | §3 | 规划中，未实现 | 无校验和计算 |
| `PUBLIC_URL` | §8 | 规划中，未实现 | 分享链接取请求 Host（前端 `${location.origin}/s/<token>`） |
| 容器非 root 运行 | §8 | 规划中，未实现 | Dockerfile 以 root 运行以兼容挂载目录 |
| 缓存磁盘预算与定期 LRU 淘汰 | §7.4 §12 | 规划中，未实现 | `CacheMB` 已定义但未接线；仅内存 LRU 有容量上限 |
| 按类型过滤文件列表 | §4.2 | 规划中，未实现 | 仅有"显示隐藏文件"开关 |
| 分享"允许上传" | §4.4 | 规划中，未实现 | 分享页只读（浏览/预览/下载/打包 zip） |
| 分享链接（过期/密码/次数/禁下载） | §4.4 | 已实现 | `shares` 表、`/api/public/*`、`/s/<token>` |
| 回收站（恢复/彻底删除/清空/按天清理） | §4.2 §14 | 已实现 | `internal/trash`、`TRASH_RETENTION_DAYS` |
| 递归文件名搜索（结果/遍历上限） | §4.2 §14 | 已实现 | `handleSearch`（200 结果 / 20000 节点） |
| 同名不覆盖（`a (1).txt`） | §14 | 已实现 | `internal/fsops` 自动改名 |
| 逐文件上传进度、独立失败 | §14 | 已实现 | `web/src/api.ts` XHR；前端串行发送 |
| 管理面板：建用户/停用/重置密码 | §4.5 | 已实现 | `/api/users` 路由与 Admin 页 |
| 存储用量统计、共享区路径配置 | §4.5 | 规划中，未实现 | 无用量统计接口；共享区路径仅环境变量 |
| 个人设置：自助改密、头像 | §4.5 | 规划中，未实现 | 仅管理员可重置密码 |
| 并发生成去重（singleflight） | §3 §7.3 | 规划中，未实现 | `go.mod` 无 `golang.org/x/sync` |
| 文件列表类型过滤、文本截断/ETag、代码高亮 | §4.2 §7.1 §7.2 | 规划中，未实现 | 纯文本整文件读取，`Cache-Control` 固定 max-age |

后续章节在标题与条目后标注上述状态词；未标注的条目视为设计意图，不代表已实现。

## 1. 目标与取舍（设计目标，实现状态见 §0）

- **核心目标**：自托管、多用户、挂载本地盘共享、响应快。
- **已被你确认的决策**：
  - 访问方式：浏览器 Web 界面 + **分享链接**（不做 WebDAV/S3）。
  - 存储：文件**直接落盘**，元数据用 **SQLite**。
  - 用户体系：每用户个人空间 + **共享区/公共盘**。
- **非目标**（保持简洁）：版本历史、全文检索、实时协同编辑、复杂 ACE 权限。后续按需增量添加。

## 2. 总体架构（状态：部分实现）

```
                      +---------------------- Docker 容器 ----------------------+
 用户浏览器 ──HTTPS──▶│  Nginx (静态资源 + gzip + 反代)                          │
                      │        │                                              │
                      │        ▼                                              │
                      │   Go 服务 (单个二进制)                                  │
                      │   ├─ HTTP API (REST)                                   │
                      │   ├─ 认证 / JWT                                        │
                      │   ├─ 文件上传/下载/预览 (流式, 断点续传)                   │
                      │   └─ 分享链接                                            │
                      │        │                                              │
                      │        ▼                                              │
                      │   SQLite (元数据)     宿主机挂载盘 (实际文件)             │
                      └────────────────────────┬──────────────────────────────┘
                                               │ Docker volume (-v /data:/share)
                             宿主机目录: /data/ 被挂载为共享区
```

**挂载模型**：宿主机把目录（如 `/data/cloud`) 通过 `-v` 挂载进容器。指定某目录映射为 **共享区（公共盘）**，每个用户还能有独立的**个人空间**。

**状态**：上图的组件与部署形态**已实现**；图中"断点续传"仅下载侧成立（Range），上传断点续传**规划中，未实现**。

| 区域 | 说明 | 可见性 |
|------|------|--------|
| 个人空间 | 每个用户自己的根目录 | 仅本人 |
| 共享区/公共盘 | 宿主机挂载进来的目录 | 全体用户 |

## 3. 技术栈（状态：部分实现）

**后端 (Go)**
- **HTTP 框架**：标准库 `net/http` + `chi`（轻量路由中间件，性能好无魔法），性能敏感路径直接用 `net/http` handler。**已实现**
- **路由**：`go-chi/chi`。**已实现**
- **鉴权**：JWT (`github.com/golang-jwt/jwt`)，AccessToken 短时 + RefreshToken 轮换。**已实现**
- **元数据存储**：`SQLite` + `modernc.org/sqlite`（纯 Go 驱动，无 CGO，便于静态编译与多平台 Docker）。**已实现**
- **密码**：`golang.org/x/crypto/bcrypt`。**已实现**
- **上传**：流式分块，服务端计算内容校验（可校验 md5/sha256）。**部分实现**：流式落盘已实现；内容校验**规划中，未实现**。
- **预览/缓存**：缩略图 `golang.org/x/image`；LRU `hashicorp/golang-lru`。**已实现**（另用 `goexif` 处理 EXIF 方向）
- **视频 HLS / Office→PDF**：通过 `ffmpeg` / `libreoffice`（容器内捆绑，限制并发）。**规划中，未实现**：镜像只装 `ffmpeg` 且仅用于缩略图（进程池上限 4），无 HLS 切片与 Office 转换。
- **并发生成去重**：`golang.org/x/sync` singleflight。**规划中，未实现**

**前端 (SPA)**
- **框架**：**React + Vite + TS**（生态大、性能好、便于后续扩展）。备选：Preact/Solid 更轻量。**已实现**
- **UI 库**：Shadcn/ui + Tailwind（简洁、可控、快速）。**规划中，未实现**：当前为自写 CSS。
- **状态**：TanStack Query（缓存/请求）+ Zustand（全局状态）。**规划中，未实现**：当前为 `fetch` + `useState`。
- **文件列表**：虚拟滚动（`@tanstack/react-virtual`）应对大目录。**部分实现**：自写虚拟列表/网格已生效，未引入该库。
- **上传/下载**：浏览器 fetch 流式处理，支持并发与进度。**部分实现**：XHR 逐文件进度已实现；上传串行，断点续传**规划中，未实现**。
- **构建产物**：静态文件由容器内 Nginx 直接托管。**已实现**

**部署**
- 单容器：Go 二进制 + Nginx 静态托管 + SQLite 数据卷。**已实现**
- `docker-compose`：一条命令起服务。**已实现**
- 反向代理（可选）：容器对外暴露 8080，前面可再接 Nginx/Caddy 做 TLS。**已实现**（容器内 Nginx 反代到 `:8080`，宿主端口由 `PORT` 决定）
- **日志**：文件日志用 `lumberjack` 自动轮转（按大小/时间、保留份数/天数、可压缩）；Nginx access/error 同样走轮转。**规划中，未实现**：仅 `slog` JSON 写 stdout。

## 4. 核心功能清单（MVP）（状态：部分实现）

### 4.1 认证与用户（状态：已实现）
- 注册/登录/登出（首个注册用户自动成为管理员）。
- JWT 鉴权 + RefreshToken。
- 管理员：创建/禁用用户、重置密码。

### 4.2 文件管理（个人空间）（状态：部分实现）
- 目录树浏览：列表、排序（名称/大小/修改时间）、按类型过滤。**部分实现**：列表与排序已实现；按类型过滤**规划中，未实现**。
- 上传：拖拽/选择，流式上传，断点续传，多文件并发，进度显示。**部分实现**：拖拽多选、流式、逐文件进度已实现；断点续传与并发**规划中，未实现**。
- 下载：单文件流式下载，多选打包 zip。
- 操作：新建文件夹、重命名、移动、复制、删除（回收站）。
- 预览：图片、视频（HLS 流式）、音频、PDF、文本/代码高亮、Markdown。**所有预览资源动态按需加载 + 多级缓存**（见 §7 预览与缓存体系）。**部分实现**：图片/视频(Range)/音频/PDF/文本已实现；HLS、代码高亮、Markdown 渲染**规划中，未实现**。
- 回收站：软删除 + 定时或手动清空。

### 4.3 共享区 / 公共盘（状态：已实现）
- 独立于个人空间的顶层入口，展示宿主机挂载目录内容。
- 全体用户可读写（按后续需要可加"只读"开关）。
- 支持与个人空间同样的文件操作与分享。

### 4.4 分享链接（状态：部分实现）
- 对任意文件/文件夹生成分享链接。
- 选项：过期时间（永久/指定日期）、访问密码、是否允许下载/上传（对文件夹）、最大访问次数。**部分实现**：过期、密码、禁下载、次数上限已实现；"允许上传"**规划中，未实现**。
- 分享链接走**独立的、无需登录**的访问路径（加签名防枚举），分享页为轻量只读视图。

### 4.5 管理与设置（状态：部分实现）
- 管理员面板：用户管理、共享区路径配置、存储用量统计、系统信息。**部分实现**：用户管理（建用户/停用/重置密码）已实现；路径配置与用量统计**规划中，未实现**。
- 个人设置：修改密码、头像（可选）。**规划中，未实现**（仅管理员重置密码）。

## 5. 数据模型 (SQLite)（状态：部分实现）

**当前实现只建 4 张表，没有 `files`/`system_config`，`users` 也没有 `storage_quota_bytes`。** 下面先保留目标模型，再列出实际表结构。

### 5.1 目标模型（规划中，未实现）

```sql
users          (id, username UNIQUE, password_hash, is_admin, storage_quota_bytes, created_at, disabled)
sessions       (token_hash, user_id, expires_at)              -- refresh token 黑名单/轮换
files          (id, parent_id?, name, is_dir, size, mime, created_at, updated_at, owner_id, deleted_at, sha256)
shares         (id, token UNIQUE, file_id, password?, expires_at, allow_download, max_uses, used, created_by)
system_config  (key PK, value)                                -- 共享区路径、默认配额等
```

- `files` 同时以 `parent_id` 表达树形结构（单表，含个人空间与共享区，用 `owner_id`/`is_public` 区分）。
- 目录路径与父 ID 冗余缓存；大目录用虚拟滚动，不做 DAG。
- 索引：`files(parent_id)`, `files(owner_id, deleted_at)`, `shares(token)`。

### 5.2 当前已实现的表（代码事实，已实现）

```sql
users    (id, username UNIQUE COLLATE NOCASE, password_hash, is_admin, disabled, created_at)
sessions (token_hash PK, user_id, expires_at)
shares   (id, token UNIQUE, scope, path, password, expires_at, allow_down, max_uses, used, created_by, created_at)
trash    (id, user_id, orig_path, trash_path, is_dir, size, deleted_at)
```

- 文件不建元数据表：以 `scope + 相对路径` 直接映射磁盘，目录列表由 `os.ReadDir` 实时读取（`internal/fsops`）；分享同样按 `scope + path` 存储。
- 索引：`trash(user_id)`、`shares(created_by)`；`sessions` 以 token hash 为主键。

## 6. 性能设计（状态：部分实现）

- **直连落盘**：文件不经任何对象存储中转，直接读写宿主机挂载目录，读写路径短。
- **流式传输**：上传/下载一律流式，杜绝把大文件载入内存；下载支持 `Range`，视频走分片。
- **静态资源**：前端构建产物由 Nginx 托管 + gzip/brotli + 强缓存哈希文件名。**部分实现**：Nginx 托管与 gzip 已实现；brotli 未配置。
- **SQLite 连接池**：单写多读，WAL 模式提升并发读性能。**已实现**（WAL + `busy_timeout` 5s + 最多 8 连接）。
- **目录缓存**：目录列表可加内存缓存 + 失效（后续）。**规划中，未实现**。
- **并发控制**：上传并发限流（信号量），避免拖垮磁盘与带宽。**规划中，未实现**。
- **分页**：列表接口分页/游标，避免一次性拉全量。**规划中，未实现**。

## 7. 预览与缓存体系（按需加载 + 缓存加速）（状态：部分实现）

原则：**预览资源一律按需生成、懒加载，生成结果缓存复用**；不做启动时全量扫描/转码。

### 7.1 预览类型与加载策略（状态：部分实现）

| 类型 | 预览形式 | 按需点 | 缓存 | 状态 |
|------|---------|--------|------|------|
| 图片 | 缩略图（grid 用）+ 原图（点开用） | 进入目录时只请求当前页的缩略图；点开才拉原图 | 缩略图落盘缓存 + `Cache-Control` | 已实现（栅格虚拟滚动按需加载） |
| 视频 | 缩略图 poster + HLS 分片播放 | 点开才触发转码，按需切片（不整片转完） | 切片落盘缓存 + HTTP Range | 部分实现：HTML5 + Range 流式已实现；视频帧封面（poster）与 HLS 切片**规划中，未实现** |
| 音频 | 播放器 + 歌词（可选） | 点开才加载 | Range 缓存 | 已实现（无歌词） |
| PDF | 浏览器内嵌 viewer + 分页 | 首屏只加载前几页 | 浏览器缓存 | 已实现（浏览器原生分页） |
| Office | 转 PDF 预览（可选 LibreOffice headless） | 点开才转换，结果缓存 | 转换结果落盘缓存 | 规划中，未实现 |
| 文本/代码 | 编辑器组件 + 懒加载内容，超限截断 | 仅读前 N KB，展开再全量 | ETag | 部分实现：纯文本内联预览；截断/ETag/高亮**规划中，未实现** |
| Markdown | 前端渲染，不落库 | 内容按需拉取 | ETag | 规划中，未实现（按纯文本显示） |
| Unknown | 只给图标 + 下载 | — | — | 已实现 |

### 7.2 三级缓存（状态：部分实现）

```
浏览器缓存 (immutable/ETag)  →  服务端内存缓存 (LRU)  →  磁盘缓存 (缓存目录)
                                                          ↕
                                                  源文件 / 实时生成
```

1. **浏览器层**：缩略图 URL 带内容指纹（`sha256` 或 mtime 签名），`Cache-Control: public, immutable`；预览 HTML/文本用 ETag/304。**部分实现**：已带 `Cache-Control`（缩略图 max-age 1 天）；指纹/immutable/ETag **规划中，未实现**。
2. **内存层**：热点缩略图 / 小文件用 LRU（如 `hashicorp/golang-lru` v2）二级缓存，命中时零磁盘 IO。**已实现**（`internal/preview`，默认 2048 项）。
3. **磁盘层**：生成类产物（缩略图、视频切片、Office→PDF）存到 `DATA_DIR/cache/`，按 `类型/内容hash/参数` 命名，断电重启不丢（同于 WebP 转码缓存）。缓存目录大小上限可配 + 定期 LRU 淘汰。**部分实现**：缩略图已落盘到 `DATA_DIR/cache/thumb/<path hash>/<mtime_size>/<size>/<q>.jpg`；视频切片/Office 产物与磁盘预算淘汰**规划中，未实现**。

### 7.3 动态按需生成流水线（状态：部分实现）

- **缩略图**：请求 `/api/files/{id}/thumb?size=256` 时，若缓存未命中 → 生成（Go `image` + 特定格式库，如 `golang.org/x/image`）→ 落盘缓存 → 响应（本次直出后续走缓存）。图片超过尺寸阈值才缩。**已实现**：实际路由为 `/api/preview/thumb?scope=&path=&size=&q=`（以路径而非 id 标识），默认 384px，`ffmpeg` 可用时优先走快路径，否则纯 Go 解码。
- **视频 HLS**：请求 `/api/files/{id}/video/master.m3u8` 时：**规划中，未实现**
  - 检查缓存目录是否有切片；没有则**边转边播**（ffmpeg 按需从当前时间点切 2~4s 粒度片段，只转请求到的段）。
  - 后台任务可异步把整片预转好（配置开关，避免占满 CPU）。
  - 转码进程池限并发（如 2 个 ffmpeg），带 CPU 配额环境变量。
- **Office/PDF**：同样按需转换 + 结果缓存 + 进程池限流。**规划中，未实现**
- **去重击穿**：同 key 并发生成用 singleflight，只算一次。**规划中，未实现**

### 7.4 鉴权与清理（状态：部分实现）

- 预览接口全部走鉴权（排除分享链接的匿名分支专门设计）。**已实现**（预览用短时 token 查询参数鉴权；`/api/public/<token>/thumb` 为独立匿名分支）。
- 后台缓存清理 job：低峰扫描 cache 目录按 LRU 淘汰，超预算回收。**规划中，未实现**

## 8. Docker 部署（状态：部分实现）

```yaml
# docker-compose.yml
services:
  starstack:
    image: starstack:latest
    ports:
      - "8080:8080"
    volumes:
      - ./data:/app/data        # SQLite + 用户文件
      - /data/cloud:/share:rw   # 宿主机目录挂载为共享区
    restart: unless-stopped
```

- 环境变量：`SHARE_ROOT=/share`（共享区挂载点）、`DATA_DIR=/app/data`、`PUBLIC_URL`（生成分享链接用）、`SECRET`（JWT 密钥）。**部分实现**：`SHARE_ROOT`/`DATA_DIR`/`SECRET` 已生效；`PUBLIC_URL` **规划中，未实现**（分享链接取请求 Host）。实际编排为宿主 `${PORT:-8290}` → 容器 80，容器内 `LISTEN=:8080`。
- 镜像：多阶段构建 —— `golang:alpine` 编译（`CGO_ENABLED=0`）→ `nginx:alpine` 拷入静态资源与二进制。**已实现**（运行阶段另装 `ffmpeg`）
- 非 root 运行，容器内挂载目录权限校验。**规划中，未实现**：当前以 root 运行，避免 bind mount 目录权限问题。

## 9. 目录结构（建议）（状态：部分实现）

> 主体已按此结构落地：`internal/api`、`auth`、`fsops`、`preview`、`store`、`trash`、`config` 均存在（分享逻辑在 `internal/api` + `store`，没有独立的 `internal/share`；`internal/fs` 实际名为 `fsops`）。差异：没有 `config.yaml`；`internal/preview` 目前只有缩略图，无 HLS/Office 模块。

```
starstack/
├── cmd/starstack/main.go
├── internal/
│   ├── api/          # HTTP handlers, 中间件, 路由
│   ├── auth/         # JWT, session, bcrypt
│   ├── fs/           # 文件系统操作: 落盘、回收站、zip、range
│   ├── preview/      # 预览: 缩略图、HLS、Office→PDF、按需生成与落盘缓存
│   ├── share/        # 分享链接生成与访问
│   ├── store/        # SQLite 数据访问
│   └── config/
├── web/              # 前端 (React+Vite+TS)
│   ├── src/
│   └── dist/         # 构建产物, 由 Nginx 托管
├── Dockerfile          # 多阶段构建镜像
├── docker-compose.yaml # 一键部署编排
├── entrypoint.sh       # 容器启动入口
├── nginx.conf          # 静态托管 + API 反代
└── docs/DESIGN.md
```

## 10. 里程碑（状态：部分实现）

1. **M1 认证 + 用户**：注册/登录/JWT/管理员。**已实现**
2. **M2 文件 CRUD**：浏览、上传、下载、重命名、移动、删除、回收站。**已实现**（断点续传、分页**规划中，未实现**）
3. **M3 共享区**：挂载目录读取与读写。**已实现**
4. **M4 预览 + 分享**：缩略图/HLS/文档预览 + 三级缓存、分享链接。**部分实现**：缩略图、图片/音视频/PDF/文本预览、分享链接已实现；HLS、Office 预览、缓存预算淘汰**规划中，未实现**。
5. **M5 打磨**：Docker 一键部署、压测、文档。**部分实现**：一键部署与文档已实现；压测无记录。

## 11. 风险与注意（状态：部分实现）

- **权限校验**：所有文件操作必须二次校验归属（防越权访问他人空间），分享链接用随机 token 而非文件路径。**已实现**
- **路径穿越**：严格校验并清理用户提交的相对路径，禁止 `..` 逃逸。**已实现**（`internal/fsops.Resolve`）
- **SQLite 并发**：WAL 模式 + 合理超时；若单实例写入压力大再考虑 PostgreSQL 或加缓存。**已实现**（WAL + `busy_timeout` 5s）
- **磁盘/配额**：可选给用户配置空间配额，防止占满共享区。**规划中，未实现**
- **上传安全**：限制文件大小（配置）、类型扫描、文件名清洗。**部分实现**：10 GiB 上限与文件名清洗已实现；类型扫描**规划中，未实现**。

## 12. 配置参数（最小化）（状态：部分实现）

原则：**开箱即用**。只允许极少数**必填**项，其余全部内置合理默认值，没有配置文件也能跑。

> **现状：没有 `config.yaml`，配置只来自环境变量。** 下面的 YAML 是目标形态，**规划中，未实现**；实际可用变量见 12.0。

### 12.0 当前实际配置（环境变量，已实现）

| 变量 | 默认 | 状态 |
|------|------|------|
| `LISTEN` | `:8290` | 已实现 |
| `DATA_DIR` | `/app/data` | 已实现（SQLite、个人空间、缓存） |
| `SHARE_ROOT` | `/share` | 已实现 |
| `SECRET` | 自动生成并持久化到 `<data_dir>/secret` | 已实现 |
| `LOG_LEVEL` | `info` | 已实现 |
| `LOG_FILE` | 空 | **部分实现**：已解析但 `main.go` 未使用，日志只写 stdout |
| `TRASH_RETENTION_DAYS` | `30`（0 = 永久） | 已实现 |

内置常量：上传上限 10 GiB（`MaxUploadMB`）、缩略图内存 LRU 2048 项、ffmpeg 缩略图并发 4。`CacheMB` 已定义但未接线，属**规划中，未实现**。

### 12.1 目标 `config.yaml`（规划中，未实现）

```yaml
# config.yaml —— 可选；全部缺省也能直接启动
listen:  ":8080"                # 默认 :8080
data_dir: "/app/data"           # 默认 /app/data（SQLite、用户个人空间、缓存目录都在这）
share_root: "/share"            # 默认 /share（宿主机挂载进来的共享区）
secret: ""                      # 默认自动生成并持久化到 data_dir/secret
public_url: ""                  # 默认用请求的 Host 拼分享链接
log:                            # 全部默认
  level: "info"
  file: ""                      # 默认只打 stdout（docker logs 即可），留空即最简
```

### 12.2 默认值策略（用户无需配置的部分）（状态：部分实现）

| 项 | 默认 | 状态 |
|----|------|------|
| SQLite 数据库文件 | `<data_dir>/starstack.db` | 已实现 |
| 缓存目录 | `<data_dir>/cache/` | 已实现（目前仅缩略图） |
| 上传大小上限 | 10 GiB | 已实现 |
| 缩略图尺寸 | 256px（可调 UI 参数, 不算配置项） | 已实现（默认 384px，可用 `size` 参数覆盖） |
| 视频转码并发 | min(2, CPU 核数/2)，CPU 配额自动探测 | 规划中，未实现 |
| 缓存清理 | 每 6 小时后台任务，磁盘预算默认 20% free 后开始 LRU 淘汰 | 规划中，未实现 |
| 日志轮转（若启用文件日志） | 100 MB/文件、保留 7 份/7 天、自动压缩 | 规划中，未实现 |

### 12.3 设计说明（状态：部分实现）

- `-v` 挂载共享区到 `/share` 即生效，**不需要额外配置**。
- `secret` 若未设置：首次启动随机生成并写盘，避免重启后 JWT/分享链接失效。
- 进阶调优（缓存上限、HLS 预转开关、配额等）通过 `config.yaml` 可选覆盖，**不在基础最小配置清单里展开**，避免主页面放了太多字段。**规划中，未实现**：当前这些项要么是内置常量，要么不存在。

## 13. 日志与轮转（状态：部分实现）

**后端（Go）**
- 结构化 JSON 日志，用 `slog`（标准库），性能好无三方依赖。**已实现**
- 默认只写 **stdout**，容器场景直接观察 `docker logs`，配合 logrotate/docer 的日志驱动即可；lumberjack 仅在显式配置 `log.file` 时启用。**部分实现**：只写 stdout 已实现；`LOG_FILE` 未接线。
- 若配置了文件日志：用 `natefinch/lumberjack` 轮转，参数齐全但默认即可：**规划中，未实现**
  - `MaxSize: 100 MB` / `MaxBackups: 7` / `MaxAge: 7 days` / `Compress: true`
- 日志分两种级别：`info`（请求、分享生成、缓存命中未命中等关键事件）、`warn/error`（异常）。请求日志只记路径/method/status/耗时/用户 ID，**不记 body**，避免隐私泄露与放大日志体积。
- nginx access/error 同样按大小或时间轮转（若用文件日志）。**规划中，未实现**

**容器**
- 默认 stdout，交给 Docker 日志驱动（`json-file` + `max-size=10m` + `max-file=3` 即可，开箱即用）。**已实现**（容器内进程写 stdout；日志驱动行为取决于部署配置）

## 14. 借鉴 Nextcloud 的设计（增量）（状态：已实现，个别除外）

只吸收经过验证、且不显著增加复杂度的设计：

- **上传永不静默覆盖**：同名文件自动保留两份（`report.txt` → `report (1).txt`），
  复制同理；上传采用 `MultipartReader` 流式落盘，不把整文件读入内存。**已实现**
- **逐文件上传进度与独立失败**：前端每个文件单独请求 + XHR 进度，单个失败不影响其余。**已实现**（前端串行发送，非并发）
- **递归文件名搜索**：限定在当前空间/目录子树内，结果与遍历节点均有上限，
  避免大目录拖垮服务。**已实现**
- **列表排序**：名称/大小/修改时间，升降序切换；目录始终优先。**已实现**
- **独立的公开分享页**：`/s/<token>` 只读页面（目录浏览、缩略图、文件预览/下载、
  整目录打包），而不是返回 JSON。分享 token 改为 `crypto/rand` 生成，
  密码使用 bcrypt 存储（兼容历史明文）。**已实现**
- **回收站保留策略**：`TRASH_RETENTION_DAYS`（默认 30 天，0 = 永久），
  启动时与每 6 小时清理一次。**已实现**

非目标保持不变：版本历史、WebDAV、实时协同、复杂 ACE 权限。
