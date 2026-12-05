# Miyabi Cookie

本项目从 [Miyabi 的 `emby-proxy` 分支](https://github.com/yzfh-ty/miyabi/tree/5d1462ff7defecfaaf2995a55e363dd68f65e4e6) 独立维护。迁移基线是 `5d1462ff`，保留原有数据库结构和 STRM 播放地址。

在「设置 → 存储源」的 115 卡片中选择「扫码获取 Cookie」，选择目标客户端并生成二维码，再用 115 手机 App 扫码确认。已有 Cookie 也可选择「粘贴 Cookie」验证。登录后即可浏览并绑定目录。同一账号可以更新 Cookie，原目录绑定与 STRM 地址继续沿用。媒体扫描、临时目录整理、离线任务和 STRM 原画 302 播放均可使用该账号的 Cookie。先前仅使用 115 开放平台授权的账号需重新绑定同一账号的 Cookie，原目录、索引和播放地址会继续沿用。下文的发布镜像和部署示例来自原项目；本项目尚未发布独立镜像。

一站式 Jav 管理平台。

Miyabi 支持直接对接 115、光鸭和本地影片进行刮削、订阅，也可由 Miyabi 作为底层服务，对 Emby 提供支持。

[Telegram Channel](https://t.me/miyabi_cn)

> [!IMPORTANT]
> 1.0.0 版本不支持老版本的数据库，请重新进行部署。

## 本分支说明（一体化 115 双目录 + 自动字幕 + 内置 Emby 302 反代）

本分支基于上游 [ppxb/miyabi](https://github.com/ppxb/miyabi)，保留上游原生刮削、扫描与 `.strm` / `.nfo` / 海报导出流程，并在其上集成 **115 双目录整理**、**自动中文字幕** 与 **内置 Emby 302 反代**，只需部署 **Miyabi + Emby 两个容器** 即可完成「下载 → 整理 → 刮削导出 → 下字幕 → 302 直链播放」闭环：

- **115 暂存 → 成品双目录整理**：离线下载落入暂存目录，完成后自动筛选正片（`>= 100 MiB`）与同目录匹配字幕，按 `番号前缀/番号/` 规范命名搬运到成品目录，避免网盘内遗留无用文件；支持每 5 分钟定时巡检暂存子目录（含目录名兜底提取番号）。
- **暂存目录自动清理与失败重试**：下载任务对应的正片整理完成后，自动删除暂存目录里遗留的种子文件夹、小广告及杂项文件（绝不删成品库与暂存根目录），清理状态持久化并在网络/限流失败后自动重试。
- **上游原生刮削与本地导出**：整理入库后自动触发上游原生刮削，直接将 `.strm`、`.nfo`、封面和剧照写入本地 `/app/data/emby/<前缀>/<番号>/` 并通知 Emby 刷新，不向网盘写入任何侧车文件。
- **自动中文字幕**：刮削并导出 `.strm` 后自动匹配下载中文字幕至同级目录，支持单集与 `-cd1`/`-cd2` 多分段影片按分卷精确匹配，并自动跳过文件名标记已有内嵌中字的影片。
- **内置 Emby 302 反代（WebUI 热生效）**：可在 Web 界面「设置 → 输出目标」一键开启 Emby 302 反代（或通过 `MIYABI_EMBY_PROXY_LISTEN` 预配置端口），客户端连接反代端口播放 `.strm` 时在进程内直接换取 115/光鸭直链并返回 `302` 重定向，媒体流量直连网盘 CDN、不经过 Emby 与 Miyabi 服务器；支持强制 DirectPlay 与浏览器 CORS 补丁。
- **独立发布工作流**：GitHub Actions 仅在推送 `v*.*.*` 标签或手动触发 **Run workflow** 时构建多架构镜像（`linux/amd64`、`linux/arm64`）与 Release；手动触发可选择 `patch` / `minor` / `major` 自动递增并推送新标签。

JavDB 目录、影片详情与磁链统一使用 `javdb.com`，可继续使用已配置的代理和账号。发现页保留分类浏览。Miyabi 导出影片时同时生成 `<番号>.nfo` 和 `movie.nfo`；再次导出时会补齐缺失的文件夹 NFO，并保留用户已有的 `movie.nfo`。

## 项目预览

![影片](./screenshots/ScreenShot_2026-09-19_131853_357.png)

![演员](./screenshots/ScreenShot_2026-12-04_155917_922.png)

## Docker 部署

> \[!TIP]
> 您可以借助 AI 完成项目的部署，如果要对公网访问，请注意网络安全。

公开镜像（本分支）：

```text
ghcr.io/yzfh-ty/miyabi
```

（上游原版镜像为 `ghcr.io/ppxb/miyabi`）

### 1. 使用 Docker CLI 运行

请将 `/path/to/data` 替换为主机上的数据持久化目录，并将 `change-this-password` 替换为自定义密码（如需使用内置 Emby 302 反代，可映射反代端口如 `-p 8091:8091`）：

```bash
docker run -d \
  --name miyabi \
  --restart unless-stopped \
  --security-opt no-new-privileges:true \
  -p 8080:8080 \
  -p 8091:8091 \
  -v /path/to/data:/app/data \
  -e MIYABI_ACCESS_PASSWORD='change-this-password' \
  ghcr.io/yzfh-ty/miyabi:latest
```

> [!NOTE]
> Miyabi 生成的 `.strm`、`.nfo`、封面与自动下载的中文字幕默认输出在 `/app/data/emby`（对应宿主机 `/path/to/data/emby`）。将导出根目录挂载到 Emby（例如 `/media`）。云下载整理的影片单独建库，路径选 `/media/Miyabi`。每个 115 已刮削目录也可独立建库，路径选 `/media/<115 目录名>`，例如绑定 `/收藏/纪录片` 后选择 `/media/纪录片`。并在 Miyabi「设置 → 输出目标」中配置 Emby 地址、API Key 以及开启「Emby 302 反代」（例如监听 `:8091`），客户端直接连接 `http://<服务器IP>:8091` 即可实现 302 直链播放。

### 2. 使用 Docker Compose（推荐）

创建 `docker-compose.yml` 文件：

```yaml
services:
  miyabi:
    image: ghcr.io/yzfh-ty/miyabi:latest
    container_name: miyabi
    restart: unless-stopped
    security_opt:
      - no-new-privileges:true
    ports:
      # 使用反向代理时可改为 "127.0.0.1:8080:8080"，仅监听宿主机回环地址
      - "8080:8080"
      # 内置 Emby 302 反代监听端口（可在 Web 界面「设置 → 输出目标」随时启停与修改）
      - "${MIYABI_EMBY_PUBLISHED_PORT:-8091}:8091"
    volumes:
      - /path/to/data:/app/data
    environment:
      - MIYABI_ACCESS_PASSWORD=change-this-password
      # 可选：首次启动时默认监听的 Emby 302 反代地址（留空则可在 Web 界面中随时开启）
      # - MIYABI_EMBY_PROXY_LISTEN=:8091
```

执行启动：

```bash
docker compose up -d
```

启动后访问 `http://<服务器IP>:8080`。自定义反代发布端口时，例如 CLI 使用 `-p 18091:8091`，或 Compose 启动前设置 `MIYABI_EMBY_PUBLISHED_PORT=18091`。在「设置 → 输出目标 → Emby 302 反代」保持容器监听 `:8091`，填写宿主机发布端口 `18091`，局域网客户端连接 `http://<服务器IP>:18091`。

查看日志：

```bash
docker logs -f miyabi
```

### 升级镜像

升级时先拉取新镜像，再重新创建容器：

```bash
docker pull ghcr.io/yzfh-ty/miyabi:latest
docker stop miyabi
docker rm miyabi
```

然后重新执行 `docker run` 命令，沿用原访问密码和数据目录。

使用 Docker Compose 时，在 Compose 目录下执行：

```bash
docker compose pull && docker compose up -d
```

### 查看镜像与容器版本

镜像构建时会通过 OCI 标签写入版本号与提交哈希。拉取 `latest` 后，可用以下命令确认实际版本号与对应 Commit：

```bash
# 查看已拉取镜像的版本与 commit
docker inspect --format 'version={{index .Config.Labels "org.opencontainers.image.version"}}  rev={{index .Config.Labels "org.opencontainers.image.revision"}}  created={{.Created}}' ghcr.io/yzfh-ty/miyabi:latest

# 查看正在运行的容器版本（将 miyabi 替换为你的容器名）
docker inspect --format 'version={{index .Config.Labels "org.opencontainers.image.version"}}  rev={{index .Config.Labels "org.opencontainers.image.revision"}}  created={{.Created}}' miyabi
```

也可以直接按指定版本标签拉取，例如 `ghcr.io/yzfh-ty/miyabi:v0.0.2`。

## 启动配置

启动配置统一使用环境变量，未设置时采用默认值。监听地址与数据目录显式设为空时会报错。Emby 集成、公开地址等运行期配置在 Web 界面中管理。

通过 `MIYABI_ACCESS_PASSWORD` 配置访问密码。未配置密码或将密码设为空时关闭门禁。**强烈建议您开启门禁**。

| 环境变量                 | 用途                                                   | 默认值                                  |
| ------------------------ | ------------------------------------------------------ | --------------------------------------- |
| `MIYABI_ACCESS_PASSWORD` | Web 入口访问密码                                       | 空，关闭门禁（强烈建议配置）            |
| `MIYABI_TRUSTED_PROXIES` | 可信代理 IP 或 CIDR，用于识别客户端 IP，多个用逗号分隔 | 空，不信任任何代理                      |
| `MIYABI_LOG_LEVEL`       | 日志级别，可选 `debug`、`info`、`warn`、`error`        | `info`                                  |
| `MIYABI_LISTEN`            | HTTP 监听地址                                                   | `:8080`                                 |
| `MIYABI_EMBY_PROXY_LISTEN` | 内置 Emby 302 反代初始监听地址（亦可在 Web 界面动态启停与修改） | 空（默认关闭，可在 Web 界面开启）       |
| `MIYABI_DATA_DIR`          | SQLite 与图片缓存目录                                           | 容器内为 `/app/data`，二进制为 `./data` |
| `MIYABI_EMBY_DIR`          | STRM 与媒体导出目录                                             | `$MIYABI_DATA_DIR/emby`                 |

部署在 nginx 等反向代理后面时，需将反向代理连接 Miyabi 时使用的 IP 填入 `MIYABI_TRUSTED_PROXIES`，以便正确识别客户端 IP。

> [!TIP]
> Emby 相关配置（服务器地址、API Key、媒体库路径、公开地址等）均在服务启动后通过 Web 界面「设置」→「输出目标」中进行可视化配置与连通性测试。公开地址未配置时默认根据监听端口自动推导。

## NSFW 警告

本软件可能存在裸露、暴力、色情或冒犯等不适宜公众场合的内容，请勿在公共场合使用本软件，避免不必要的纷争。

## 特别鸣谢

感谢 [莫愁](https://github.com/zk020106) 的 token，感谢 [老罗](https://github.com/luoqiz) 的115账号。

## 致谢

本项目参考了以下项目的部分实现，在此表示衷心的感谢！

- [javdb-cli](https://github.com/FlanChanXwO/javdb-cli)

同时感谢社区 [LinuxDO](https://linux.do) 的帮助。

## 免责声明

本项目仅供学习、研究和技术交流使用。项目作者与任何第三方服务、原始应用或内容提供方无关。
使用者应自行遵守当地法律法规以及相关服务条款。因使用本项目产生的任何法律、版权、账号、数据或财务风险均由使用者自行承担。

## License

[GNU GPL v3](./LICENSE)
