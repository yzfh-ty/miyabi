# Miyabi

一站式 Jav 管理平台。

Miyabi 支持直接对接 115、光鸭和本地影片进行刮削、订阅，也可由 Miyabi 作为底层服务，对 Emby 提供支持。

[Telegram Channel](https://t.me/miyabi_cn)

> [!IMPORTANT]
> 1.0.0 版本不支持老版本的数据库，请重新进行部署。

## 本分支说明（配合 `115helper` + MediaWarp）

本分支基于上游 [ppxb/miyabi](https://github.com/ppxb/miyabi)，重点针对「**Miyabi 负责 115 下载/整理/刮削/字幕 + `115helper` 生成 `.strm` + MoviePilot MediaWarp 反代播放**」场景做了增强：

- **115 暂存 → 成品双目录整理**：离线下载落入暂存目录，完成后自动筛选正片（`>= 100 MiB`）与同目录匹配字幕，按 `番号前缀/番号/` 规范命名搬运到成品目录；支持每 5 分钟定时巡检暂存子目录（含目录名兜底提取番号）。
- **暂存目录自动清理与失败重试**：下载任务对应的正片整理完成后，自动删除暂存目录里遗留的种子文件夹、小广告及杂项文件（绝不删成品库与暂存根目录），清理状态持久化并在网络/限流失败后自动重试。
- **按来源隔离刮削**：115 可设为「仅整理、不刮削」，本地 `.strm` 目录开启实时监控（Linux `inotify`）与就地刮削（仅写侧车 NFO/封面/剧照，不改写 `.strm` 内容），并支持单部手动纠偏番号重刮与删除 `.strm` 后自动清理云端幽灵条目。
- **自动中文字幕**：刮削完成后自动匹配下载中文字幕至 `.strm` 同级目录，支持单集与 `-cd1`/`-cd2` 多分段影片按分卷精确匹配。
- **独立发布工作流**：GitHub Actions 仅在推送 `v*.*.*` 标签或手动触发 **Run workflow** 时构建多架构镜像（`linux/amd64`、`linux/arm64`）与 Release；手动触发可选择 `patch` / `minor` / `major` 自动递增并推送新标签。

## 项目预览

![影片](./screenshots/ScreenShot_2026-09-19_131853_357.png)

## Docker 部署

> \[!TIP]
> 您可以借助 AI 完成项目的部署，如果要对公网访问，请注意网络安全。

公开镜像（本分支）：

```text
ghcr.io/yzfh-ty/miyabi
```

（上游原版镜像为 `ghcr.io/ppxb/miyabi`）

### 1. 使用 Docker CLI 运行

请将 `/path/to/data` 替换为主机上的数据持久化目录，并将 `change-this-password` 替换为自定义密码（若配合 `115helper` 进行本地 `.strm` 刮削，可额外挂载本地 `.strm` 目录）：

```bash
docker run -d \
  --name miyabi \
  --restart unless-stopped \
  --security-opt no-new-privileges:true \
  -p 8080:8080 \
  -v /path/to/data:/app/data \
  -e MIYABI_ACCESS_PASSWORD='change-this-password' \
  ghcr.io/yzfh-ty/miyabi:latest
```

若配合 `115helper` 进行本地 `.strm` 刮削，可在上述命令中额外追加 `-v /path/to/strm:/media/strm`。

> [!NOTE]
> 如果使用 Miyabi 自带 Emby 导出，生成的 STRM 播放直链与元数据默认输出在 `/app/data/emby`（对应宿主机目录 `/path/to/data/emby`）。若改用 `115helper` 生成 `.strm`，只需在 Web 界面将本地 `.strm` 目录添加为本地来源并开启刮削，115 来源关闭刮削，Emby 设置与通知均无需配置。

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
    volumes:
      - /path/to/data:/app/data
      # 配合 115helper 使用时，挂载宿主机本地 .strm 目录以启用 inotify 实时监控与就地刮削
      # - /path/to/strm:/media/strm
    environment:
      - MIYABI_ACCESS_PASSWORD=change-this-password
```

执行启动：

```bash
docker compose up -d
```

启动后访问 `http://<服务器IP>:8080`。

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
| `MIYABI_LISTEN`          | HTTP 监听地址                                          | `:8080`                                 |
| `MIYABI_DATA_DIR`        | SQLite 与图片缓存目录                                  | 容器内为 `/app/data`，二进制为 `./data` |
| `MIYABI_EMBY_DIR`        | STRM 与媒体导出目录                                    | `$MIYABI_DATA_DIR/emby`                 |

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
