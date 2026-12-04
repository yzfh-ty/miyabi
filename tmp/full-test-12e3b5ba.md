# Miyabi 全量测试报告

测试日期为 2026 年 12 月 4 日。测试基线为 `12e3b5ba`（`Remove legacy 115 OpenAPI authentication and requests`），复测包含本提交对 `web/package.json` 的修复。

## 环境

- Docker Engine 29.7.2，Linux amd64，Go 1.27.4，Node.js 24.22.2。
- 从 Git 快照构建前后端。Go 和前端检查容器断开外网，分别复用只读 Go 模块缓存和现有前端依赖的副本。
- Miyabi 与 Emby 模拟服务位于 Docker 内部网络 `miyabi-full-VpIpERvU`，使用独立的 SQLite、媒体样本和进程内代理监听端口。两个容器均未发布宿主机端口。生产容器、数据库和媒体目录未参与测试。
- 保留 `miyabi-full-app-VpIpERvU` 和 `miyabi-full-emby-VpIpERvU` 供后续测试。内部服务地址分别为 `http://app-fixture:8080`、`http://app-fixture:8091`（内置代理）和 `http://emby-fixture:8096`。应用使用本轮构建的镜像 `miyabi-cookie:full-test-12e3b5ba-vpiper-20261204`。

## 自动化检查

| 检查 | 结果 |
| --- | --- |
| `go test -mod=readonly -count=1 -json -coverprofile=… ./...` | 73 个有测试的包通过，1 个包无测试。1,227 个顶层测试和 34,134 个子测试通过，分别跳过 19 个顶层测试和 11 个子测试。失败 0 个。 |
| Go 语句覆盖率 | `go tool cover -func` 的总计为 30.7%，按本次 Go 覆盖率文件统计。 |
| `go vet -mod=readonly ./...` | 通过。 |
| Linux amd64、arm64 发布参数编译 | 均通过，产物均为静态链接 ELF。实际运行验证在 amd64 上完成。 |
| `vitest run` | 34 个文件、196 个测试全部通过。 |
| `oxlint src tests` | 通过。 |
| `vite build && tsc --noEmit` | 通过。 |
| 干净检出的独立 `typecheck` | 基线失败。修复后在缺少路由生成文件的环境中通过。 |
| `oxfmt src tests vitest.config.ts --check` | 失败，现有 11 个文件需要格式化。 |

Go 跳过项包括第三方实时源用例、需要额外人像样本的海报用例，以及现有番号用例按夹具条件跳过的子项。自动化套件覆盖了 115 Cookie、光鸭、离线任务、媒体扫描、刮削、STRM 导出、字幕、播放和代理等功能的仓库内测试路径。

## 运行容器验证

| 检查 | 结果 |
| --- | --- |
| 前端静态资源 | 首页、SPA 深链接、带内容哈希的静态资源缓存和缺失资源状态码通过。 |
| 门禁 | 匿名访问受保护 API 返回 401。登录后会话有效。 |
| Web API | 设置、存储源、媒体库、任务、离线任务、订阅和历史等 13 个读取入口通过。 |
| 本地媒体扫描 | 配置本地目录，扫描样本、建立影片索引并打开影片详情通过。 |
| 本地播放 | 匿名请求拒绝，已登录用户的 HEAD 与 HTTP Range 请求通过，Range 返回 206 和正确字节。播放进度写入后可从历史读到。 |
| Emby 联调 | 独立模拟容器的连接测试、配置持久化和代理转发通过。带 Emby 测试认证的 HTTP STRM 请求返回正确的 302 `Location`，未认证请求交回上游。 |
| 重启与 SQLite | Miyabi 重启后媒体索引、Emby 设置与代理监听恢复。`PRAGMA quick_check` 返回 `ok`。 |
| Chrome 无头浏览器 | 从设置深链接进入后，应用 JavaScript 渲染出访问门禁。 |

## 修复与剩余范围

- 修复 `web/package.json` 中独立类型检查命令。干净检出时，`tsc` 找不到 TanStack 生成的路由模块。修复后先通过现有 Vite 配置生成路由，再执行 `tsc --noEmit`。前端测试、Lint、构建和类型检查已复跑，修复已通过只读复核。
- 格式检查涉及 `src/api/emby-proxy.ts`、`src/api/pan.ts`、`src/features/discover/category-filters.tsx`、`src/features/movie-detail/magnets.tsx`、`src/features/settings/cookie-login-dialog.tsx`、`src/features/settings/emby-proxy-section.tsx`、`src/features/settings/pan-directory-dialog.tsx`、`src/features/settings/qr-login-dialog.tsx`、`src/features/sources/sources-section.tsx`、`tests/browse-history.test.ts`、`tests/client.test.ts`。按项目的格式化约定记录结果。
- 本轮容器实测使用 Emby HTTP 模拟服务。真实 Emby、115、光鸭和其他第三方源的端到端联调需指定测试服务、测试账号注入方式、专用目录和允许的操作。
- 本机缺少原始 `Dockerfile` 的 `node:24-bookworm-slim` 与 `golang:1.27-bookworm` 镜像，且 Docker 构建阶段包含依赖安装。原始 Dockerfile 的完整发布构建未执行。本轮已用现有依赖完成双架构编译，并构建与启动独立的 amd64 `scratch` 镜像。复现原始构建的命令为 `docker build -t miyabi-cookie:dockerfile-test .`。
