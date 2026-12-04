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

## 真实 Emby、115 和刮削联调（2026-12-04）

测试代码为上一轮报告记录的同一运行镜像，工作区基线为 `89b2922a`。使用独立的 Miyabi 测试容器 `miyabi-live-app-8OaRfHSa` 和真实 Emby 测试容器 `miyabi-live-emby-8OaRfHSa`，Emby 版本为 `4.10.2.0`。两个容器共用测试目录 `/media`，配置和数据库分别存放。115 由用户在测试 Miyabi 中扫码登录并绑定成品、暂存目录。光鸭不在本轮范围内。

| 检查 | 结果 |
| --- | --- |
| Emby 初始化 | 完成独立管理员、测试电影库和集成 API Key 的设置。Miyabi 用 Emby 容器地址成功完成连通性测试并启用代理。 |
| 115 登录、目录与扫描 | 测试账号在线，成品与暂存目录均绑定且可读取。成品目录首层 6 项，暂存目录 0 项；Miyabi 递归建立 8 条影片索引，最近一次扫描任务完成。 |
| 真实刮削与重试 | 初次 2/8 成功。对 6 条失败项批量重试后累计 4/8 成功。最新 4 条失败均报告 JavDB 查询失败，其中 2 条同时报告 FANZA 失败。运行日志记录了 JavDB 超时。测试实例未登录 JavDB。 |
| 导出 | 共 8 份 STRM、4 份有效 NFO、8 张 JPEG 和 3 份带有效时间轴的 SRT。4 部刮削失败的影片均保留 STRM 并进入 Emby 媒体库。 |
| Emby NFO 与字幕 | 镜像附带的 NFO 读取器加载后，手动刷新 4 部影片均导入演员和类型，3 部的标题与 NFO 一致，1 部仍显示文件名。Emby 识别 3 条外挂字幕，抽测字幕下载返回 200 并包含有效时间轴。 |
| Emby 原画直连 | 抽测 2 部刮削成功影片，PlaybackInfo 支持 DirectPlay，禁用转码。经代理请求实际返回 302，115 CDN 的 Range 请求返回 206 并读取到媒体字节。另抽测 2 部刮削失败影片，均返回 302 和 CDN 206。 |
| Miyabi 原画直连与历史 | 导出 STRM 直连请求返回 302。内置播放器以同一 User-Agent 建立会话和分段读取时返回 206、读到 1,024 字节，播放进度写入历史。测试工具改用不同 User-Agent 的一次请求被 CDN 返回 403。 |
| 刷新和持久化 | Emby 收录全部 8 条 STRM，日志记录媒体更新请求，Miyabi 通知队列为空。测试 Emby 与 Miyabi 分别重启后，115 会话、目录绑定、影片索引和代理配置恢复。测试 SQLite `PRAGMA quick_check` 通过。 |
| 真实离线任务 | 列表查询通过，当前无历史任务、暂存目录为空。新增下载、整理移动、自动清理、取消和候选切换未实测，需另选可写且可处置的测试数据。 |

Emby 初次启动时，测试镜像的 `/config/config` 目录缺失，补齐后还需将其交给容器运行用户。`/config/plugins` 也需要该用户可写，修正后重启加载 19 个随镜像提供的插件，包括 NFO 读取器。这些修复仅调整测试实例的数据目录。JavDB 和 FANZA 的外部错误目前没有证据指向可修复的 Miyabi 代码缺陷。Emby 中单条标题回退仍有待定位。

容器保留供继续联调，端口仅绑定 Docker 宿主机回环。记录时 Miyabi、Emby、代理端口分别为 `32777`、`32776`、`32778`。容器重启后可用 `docker port` 查询重新分配的端口。

### 真实联调补测

- 将 Emby 播放范围扩大到库内全部 8 部影片。8/8 的 PlaybackInfo 均可 DirectPlay，均不需要转码。8/8 次播放请求返回外部 302，115 CDN 对 `Range: bytes=0-1023` 均返回 206、准确的 `Content-Range` 和 1,024 字节媒体数据。
- 通过 Emby 代理逐一下载全部 3 条外挂字幕，3/3 返回 HTTP 200 和有效时间轴。4 部已刮削影片的主封面均通过代理返回 HTTP 200 和图片数据。
- 复核单条标题差异。Miyabi 标题与该条 NFO 的标题一致，Emby 条目未锁定，已导入 NFO 的类型，但显示名仍为文件名。现有证据未定位 Emby 采用文件名的原因。
- JavDB 仍未登录，媒体库仍有 4 条刮削失败。115 离线任务列表为空。登录后刮削复测与真实离线下载仍待测试输入。

### JavDB 登录后复测

- 用户登录后，测试实例的 JavDB 账户状态为已登录。使用 JavDB 分类浏览和分类标签入口实测均返回 HTTP 200，分别获得请求的 3 条影片和 11 项标签。
- 刮削重试 API 为剩余 4 部影片建立 4 个任务，全部执行结束。2 条仍为 JavDB 查询失败，另 2 条为 JavDB 与 FANZA 查询失败，与登录前的失败分布一致。影片状态仍为 4 部完成、4 部失败。
- 番号刮削中的 JavDB 解析使用独立的网页搜索请求，分类登录会话用于分类接口。分类请求成功与刮削搜索通过是两项独立结果。对同一批影片调用应用内排除 JavDB 的资料解析入口，2 条返回 FANZA 上游错误（502），2 条没有找到可确认资料（404）。当前测试实例的应用代理关闭，现有错误证据未定位到可以修复的代码缺陷。
- 导出仍为 8 份 STRM、4 份 NFO、8 张 JPEG、3 份 SRT。Emby 代理保持运行，SQLite `PRAGMA quick_check` 通过，Emby 待发送通知队列为空。真实 115 离线提交与整理仍待提供可使用的测试资源。

### JavDB 认证刮削修复与 115 离线复核

- 原有番号解析固定请求匿名网页。实测 5 个样本的 `/search` 均返回 302 并跳转登录页。用测试实例现有 JavDB 会话查询官方 App API，已知影片可命中，且此前失败的一部可通过番号候选命中并读取详情。
- 已登录时，JavDB 刮削通过官方 App API 搜索番号和读取详情。明确认证拒绝时回退到原有匿名路径，限流及其他错误直接返回。测试覆盖认证成功、不会向匿名搜索或镜像发送会话、认证拒绝回退、限流返回和忽略无关搜索字段。相关 6 个 Go 包和 `go test -mod=readonly ./...` 均通过。
- 以 `miyabi-cookie:live-javdb-auth-final-20261204` 更新独立 Miyabi 联调容器，保留原本的测试数据与端口。重跑 4 条失败项后，1 部通过认证 JavDB 完成刮削，累计 5/8。其余 2 部复现 FANZA 请求错误，1 部未找到可确认资料。JavDB 查询失败未再出现。测试库有 8 份 STRM、5 份 NFO、10 张 JPEG、3 份字幕。
- 新增 NFO 的标题与 Miyabi 一致。Emby 仍保有 8 部影片，新完成影片支持 DirectPlay。Emby 通知队列为空，但条目未自动体现新增字段。单条手动刷新后标题、类型与 NFO 一致，NFO 本身没有演员字段。SQLite `quick_check` 通过。
- 115 离线、网盘和整理的回归测试通过，覆盖任务提交、完成后触发扫描、整理和暂存清理重试。真实测试账号已绑定两目录；真实提交仍需一份已获许可的「影片番号 + 来源已列出的磁力」。测试资源至少含一个 100 MiB 视频，才能覆盖整理。暂存清理调用 115 的 `/rb/delete` 回收站接口，待真实任务完成后确认结果。

### 已知问题与验收状态

| 项目 | 当前结果 |
| --- | --- |
| 刮削稳定性 | 26 个来源均已启用，按番号格式筛选。剩余 3 部中，前 2 部在 JavDB 和 JavBus 未命中，FANZA、Avwho、JavBooks、R18.dev、CodeAV、Jav321、Avmoo、Duga、FreeJavBT 均返回请求错误。第 3 部在 JavDB 未命中，FC2、FC2DB、CodeAV、Avmoo、FreeJavBT 返回请求错误。将探针切换到公网 DNS 后，前 2 部在 9 个适用来源均未获得匹配，第 3 部在 FC2 和 FC2DB 均命中。旁路仍对这两个域名返回 Fake-IP，Miyabi 容器的刮削状态待 DNS 调整后复测。原 8 部样本整体成功 5/8。 |
| Emby 自动更新元数据 | 已修复并通过 Linux Emby 4.10.2.0 真实联调。重新刮削可自动更新已入库条目的标题和类型，5 个已刮削条目的标题均与 NFO 一致。真实 Linux 分卷导入已验证，Windows 路径映射已通过自动化，仍待真实 Windows Emby 联调。 |
| 115 离线闭环 | 已通过一次真实账号联调。任务提交、自动切换候选、下载、搬运、成功候选暂存回收、刮削和 Emby 302 播放均通过。真实手动换源和取消也已通过。取消后的完整文件仍可能进入定时整理计划，本轮确认实际生成了计划。 |
| 发布构建与代码检查 | Linux amd64 和 arm64 编译已通过，amd64 隔离运行镜像已验证。仓库原始 Dockerfile 的完整发布构建仍未执行。前端格式检查仍报告 11 个文件。 |

当前测试未发现 README 所列核心链路有缺失的实现。已有影片的 115 扫描、STRM 导出、Emby 入库和原画播放已通过，8/8 部测试影片完成了真实 302 跳转和 115 CDN 206 分段读取。已通过一次真实 115 离线闭环。仍待观察刮削稳定性和失败候选的残留处理。Emby 自动刷新已通过 Linux 单文件条目实测，详细复测见下节。

### Emby 自动更新元数据修复

- 检查了 Cookie 分支的基线 `5d1462ff` 和 `ppxb/miyabi` 上游 HEAD `b61f4e20`。两者在刮削发布后都提交影片目录通知，现有目录被标为 `Created`，没有定向刷新已入库条目。用相同请求在 Emby 4.10.2.0 上复现。等待 78 秒后，目录 `Created`、STRM `Modified` 和 NFO `Modified` 都没有导入新增标题或类型。针对该条目的完整刷新在启用 `ReplaceAllMetadata` 后更新了标题和类型。[上游通知代码](https://github.com/ppxb/miyabi/blob/b61f4e202dcb618e1cd4b6c858f119aa80d02478/internal/emby/service.go) [Emby 媒体更新接口](https://dev.emby.media/reference/RestAPI/LibraryService/postLibraryMediaUpdated.html)
- 刮削发布提交后，继续发送目录入库通知，并在同一持久化队列为 NFO 记录定向刷新。按完整路径查找已入库的同名 STRM 或分卷条目，然后请求完整元数据刷新。目录批处理与单条刷新独立结算，失败条目沿用队列退避，避免重发已成功的目录通知或阻塞其他 NFO。图片使用默认刷新模式。
- 独立联调容器用修复后的镜像完成真实重新刮削。一个预先写入旧标题并清空类型的 Emby 测试条目自动恢复了 NFO 标题和类型。重新刮削后，原先显示文件名的条目也已恢复。全部 5 个已刮削的 115 条目的 Emby 标题现在与 NFO 一致，临时样本清理后 Emby 保留 8 部真实测试影片。
- 通知、刮削和应用回归测试通过，`go test -mod=readonly ./...` 通过。真实联调使用 Linux 上的 Emby 4.10.2.0。自动化覆盖选择匹配的分卷路径，真实分卷和 Windows Emby 未复测。完整刷新可能覆盖匹配的 Emby 条目中手工编辑的元数据。


### 真实 115 离线下载闭环验收

- 用已扫码的独立 115 测试账号，从 Miyabi 的 JavBus 资源列表选择尚未入库的影片。提交前成品目录首层 6 项、暂存目录 0 项。初选资源标示约 589.3 MiB。115 接受提交后，首个候选远端失败，Miyabi 自动切换到第二候选，实际成品约 5,850.9 MiB。任务进度 100%，最终状态为 `done`，阶段为 `in_library`，共尝试两次。
- 成功候选的正片搬入成品目录并直接建立索引，成品目录首层增至 7 项。新增影片自动刮削、生成 NFO 和 STRM，并自动进入真实 Emby。Emby 标题与 NFO 一致，DirectPlay 通过，代理返回 302，115 CDN 对分段请求返回 206 并交付 1,024 字节。更新测试镜像后播放复测仍通过。
- 成功候选的暂存目录从暂存根目录消失，115 回收站查询有同番号记录。重试文件详情时，115 返回 `800001`（目录不存在）。旧客户端把这个响应当成上游错误，造成回收状态没有结算。加入 `ErrNotFound` 映射后，独立容器启动后的自动重试将本次任务标记为 `staging_cleaned=true`，SQLite `quick_check` 通过。
- 另一个暂存目录的 ID 与成功候选不同，且其中仍有一份至少 100 MiB 的视频。该目录留在暂存区。取消任务、手动切换和失败候选残留去向仍待覆盖。本轮实际验证的是自动切换和成功候选回收。
- 115 Cookie 文件操作中的目录不存在回归通过，`pan`、`drive`、`offline` 相关测试和 `go test -mod=readonly ./...` 均通过。修复已运行在独立联调容器，镜像为 `miyabi-cookie:live-115-offline-recycle`。

### 115 报失败但已生成完整正片的处理

- 真实暂存样本与首选 JavBus 资源同名，视频在第一条任务提交约 1 秒后出现，比第二条提交早 13 秒。115 文件详情和 Android 目录列表均标记该视频已完成。全量读取 617,920,687 字节，SHA-1 与 115 记录一致，FFmpeg 成功解码开头和接近末尾的片段。历史中未查到首个候选的远端条目，无法确认它当时报失败时是否提供了文件或目录 ID。
- 对 115 报失败且明确给出输出位置的当前候选，先核验该位置属于绑定暂存目录，且其中至少有一份达标视频、所有达标视频均标记完成。验证通过后先保存整理计划与原父目录，再按正常流程搬运、入库和回收。没有确定位置或文件未完成时，保留原有切换流程。自动切换恢复和同磁力已存在的提交路径也执行这一检查。
- 回归覆盖完成、未完成、缺少位置、已排队换源和 115 已存在同磁力等情况，`go test -mod=readonly ./...` 通过。修复部署到独立联调容器后，115 登录和双目录绑定、已完成离线记录、回收标记、SQLite 完整性及 Emby 302 / 115 CDN 206 复测通过。真实历史的失败响应无法重放，接管分支使用受控回归验证。保留已有成品和此前暂存的视频。


### Emby 分卷及路径补测

- 在真实 Linux Emby 4.10.2.0 中，`-cd1.strm` 与 `-cd2.strm` 被识别为一个分卷条目。只提供公共 `<番号>.nfo` 时，完整刷新仍不读取其标题和类型。使用首卷同名 NFO 或目录级 `movie.nfo` 均可读取。
- 分卷导出现在补写带 Miyabi 标记的 `movie.nfo`，保留原有公共 NFO 和用户的侧车文件。由最终导出函数新生成的两卷 STRM 已在真实 Emby 导入正确标题。旧分卷需要重新刮削或重建才能补写。番号更正后旧目录可能保留生成的 `movie.nfo`。
- 修复 Linux Miyabi 到 Windows Emby 的盘符与 UNC 路径映射，以及从远端媒体根 `/` 映射回本地导出目录。自动化测试覆盖路径分隔符、根路径大小写、相邻路径和越界路径。真实 Windows Emby 尚未联调。
- 46 个 Go 测试包通过。最终镜像已部署到独立联调容器，115 登录与绑定、离线历史和 Emby 代理状态均通过。对照样本已移入本地回收站，Emby 保留 9 部真实测试影片。
- 两个 FANZA 样本的请求错误已定位为测试网络将站点解析到 Fake-IP `198.18.0.0/15`，触发 Miyabi 的目标地址保护。通用 GraphQL 请求返回 200。应由测试环境提供可公开解析的 DNS 响应，再对失败样本做刮削复测。此结果仅确认 FANZA 的两个请求，不代表其他来源的错误原因相同。

### 旁路由 FANZA DNS 修复

- 测试容器经 Docker DNS、宿主机 `systemd-resolved` 使用旁路由 DNS。旁路由开启 OpenClash Fake-IP 和 DNS 重定向，FANZA 域名的 UDP 查询曾返回 `198.18.1.253`。测试时，公共 DNS 的 TCP 查询和 DoH 均返回 `35.190.118.88`。
- 在旁路由现有 `/etc/openclash/custom/openclash_custom_overwrite.sh` 中追加 `api.video.dmm.co.jp` 单域名持久化过滤。最终表达式已通过本机 OpenClash 覆写校验，重启后过滤项从 22 条增至 23 条。旁路由和宿主机对 FANZA 均返回公网地址，对照域名仍返回 Fake-IP。原分流覆写脚本内容保留。原脚本备份位于 `backups/openclash-fanza.JLRQtNkU/`。
- 复测两个受影响的真实样本。项目 FANZA 客户端均正常完成查询，结果为未命中。独立 Miyabi 容器的两条刮削任务均返回未找到可确认的资料，FANZA 查询错误为 0。本次改动解决 DNS 拦截，样本资料匹配状态未改变。


### 手动换源、取消与其它来源补验

- 使用新的真实 115 任务验证。任务提交、手动切换磁力和取消均返回 HTTP 202。换源后仍为同一任务，尝试数由 1 变为 2。取消后应用与 SQLite 持久化状态均为 `cancelled`，115 最近三页任务列表未发现该任务的两条磁力，上一条测试的已完成任务仍在。重启独立 Miyabi 后取消状态仍保留。
- 取消后的两个同番号暂存目录仍含文件，其中一个视频达到了 100 MiB 整理门槛，且 115 列表标记完成。启动时的周期整理为该影片创建了持久化搬运计划，随后遇到 115 响应格式异常。检查时还没有入库。当前暂存扫描会把取消任务的这一类完整结果当成可整理的暂存文件。
- 对 10 个补充来源域名进行 DNS 对照，旁路 DNS 均返回 Fake-IP，公共 TCP DNS 均返回公网地址。只读探针复用项目来源客户端及其目标地址检查，并在进程内使用公网 DNS。前两部在 FANZA、Avwho、JavBooks、R18.dev、CodeAV、Jav321、Avmoo、Duga、FreeJavBT 均未获得匹配。第三部在 FC2 与 FC2DB 均获得匹配，其余对应来源未获得匹配。探针测试期间未改动旁路由或应用的 DNS 配置。
- 离线取消、手动换源、Emby 路径与 NFO 刷新的定向回归均通过。前端格式检查仍报告同样的 11 个文件。当前主机是 Linux，真实 Windows Emby 尚未提供。原始 Dockerfile 依赖本机未缓存的 `node:24-bookworm-slim` 和 `golang:1.27-bookworm`，且需要在构建中下载依赖。其完整构建仍待验证。
