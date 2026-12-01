# StarStack

本地私有云盘：多用户、Go 后端、React 前端、Docker 一键部署、挂载本地盘共享。

## 功能（当前实现）

- 多用户认证（JWT + RefreshToken 轮换，首个用户自动为管理员）
- 个人空间 + 共享盘（宿主机目录挂载）
- 文件操作：上传（多文件/拖拽、流式、逐文件进度、同名自动保留两份
  `a (1).txt`）、下载（Range/断点续传）、新建目录、重命名、移动、复制、删除（进回收站）
- 递归搜索：按文件名在当前空间内查找（结果上限保护）
- 列表排序：名称 / 大小 / 修改时间（升降序）
- 回收站：列表、恢复、彻底删除、清空、按天自动清理
- 预览（按需 + 缓存）：图片缩略图（内存 LRU + 磁盘缓存）、
  图片/视频(HTML5+Range)/音频/PDF/文本 内联预览
- 分享链接：独立只读页面 `/s/<token>`（目录浏览、文件预览/下载、可选密码/
  过期/次数上限/禁下载；随机 token、密码 bcrypt 存储）
- 管理面板：创建用户、停用/启用、重置密码

> [docs/DESIGN.md](docs/DESIGN.md) 是**目标设计**，其中部分能力尚未实现；当前实现状态以该文档开头的「实现状态：规划 vs 已实现」表为准（缩略图、分享、回收站等已实现；HLS、LibreOffice 预览、`files` 表、`config.yaml`、日志轮转等仍为规划）。

## 本地开发

```bash
# 常用命令（详见 make help）
make build        # 编译后端到 bin/
make run          # 本地启动后端（默认 :8290）
make web-dev      # 前端 HMR（/api 代理到 :8290）
make test         # Go 测试 + vet

# 或手动：
# 后端
LISTEN=:8290 DATA_DIR=./data SHARE_ROOT=./share go run ./cmd/starstack
# 前端（vite 代理 /api → :8290）
cd web && npm install && npm run dev
```

## Docker 部署

```bash
make up          # = docker compose up -d --build (docker-compose.yaml)
make image       # 仅构建镜像
make logs        # 查看日志
make down        # 停止

# 或手动：
docker compose up -d --build
# 打开 http://localhost:8290 ，首个注册用户即管理员
```

挂载说明：`docker-compose.yaml` 中 `SHARE_DIR`（默认 `/data/cloud`）即宿主机目录→共享盘，
通过 `SHARE_DIR=<本地目录> docker compose up -d` 或修改该卷路径指向任意本地目录。

环境变量（全部可选，见 docs/DESIGN.md §12.0「当前实际配置」）：

| 变量         | 默认        | 说明                                     |
| ------       | ------      | ------                                   |
| `LISTEN`     | `:8290`     | 后端监听                                 |
| `DATA_DIR`   | `/app/data` | SQLite、个人空间、缓存                   |
| `SHARE_ROOT` | `/share`    | 共享盘挂载点                             |
| `SECRET`     | 自动生成    | JWT/分享签名密钥（留空随机生成并持久化） |
| `LOG_LEVEL`  | `info`      | `info` / `debug`                         |
| `TRASH_RETENTION_DAYS` | `30` | 回收站自动清理天数（0 = 永久保留）      |

## 测试

```bash
go test ./...          # 单元测试
go build ./... && go vet ./...
```
