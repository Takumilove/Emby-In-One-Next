# Emby-In-One-Next

<div align="center">

多 Emby 服务器聚合代理网关，将多个 Emby 实例合并为单一客户端入口

[![Release](https://img.shields.io/github/v/release/Takumilove/Emby-In-One-Next?color=brightgreen&label=Release&logo=github)](https://github.com/Takumilove/Emby-In-One-Next/releases)
[![Stars](https://img.shields.io/github/stars/Takumilove/Emby-In-One-Next?color=yellow&label=Stars&logo=github)](https://github.com/Takumilove/Emby-In-One-Next/stargazers)
[![Go Version](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Docker](https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker&logoColor=white)](https://www.docker.com/)
[![License: GPL v3](https://img.shields.io/badge/License-GPL%20v3-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Platform-Linux%20%7C%20amd64%20%7C%20arm64%20%7C%20armv7-lightgrey)]()

[快速部署](#快速部署) • [功能说明](#功能说明) • [配置参考](#配置参考) • [运维与排障](#运维与排障) • [更新日志](Update.md) • [English](README_EN.md)

</div>

---

## 背景与致谢

**Emby-In-One-Next** 基于 [ArizeSky/Emby-In-One](https://github.com/ArizeSky/Emby-In-One)（原作者 [@chen3861229](https://github.com/chen3861229)）独立维护与演化，确立了独立的 `V1.0.0+` 版本线。项目重点放在多服聚合稳定性、第三方客户端路由兼容、多用户并发限制以及网盘/直连场景下的播放体验。

感谢原作者 [@chen3861229](https://github.com/chen3861229) 的初始架构实现，也感谢 [@ssabv](https://github.com/ssabv) 在 302 直链透传、分页拉取和图片重定向上的贡献。本项目遵循 [GPL-3.0](LICENSE) 协议开源。

---

## 功能说明

### 跨服聚合与播放
- **媒体库合并与片源去重**：将多个上游 Emby 的媒体库、搜索结果、最新添加合并为统一视图；同一影片在多个节点存在不同画质时合并为同一个条目的多版本 `MediaSources`，元数据按「优先标记 > 中文 > 简介长度 > 节点顺序」择优。
- **首页「继续观看」与「接下来观看」**：汇总多服播放进度并补齐缺失的 `RunTimeTicks`、`SeriesName` 与 `PlayedPercentage`；针对非管理员上游账号查询 `/Items` 返回 403 的情况，自动切换 `/Users/{userId}/Items` 并辅以单项并发兜底与 60 秒有界元数据缓存；支持跨服 `NextUp` 剧集续播。
- **跨服封面精准路由与回退**：记录 `(虚拟 ID, 图片 tag)` 与来源上游的映射关系，图片请求按 `tag` 直达来源节点；主节点返回 404 时按用户权限自动回退至其他在线副本，且不缓存非 `2xx` 错误响应。
- **流媒体调度与分页扫描**：支持代理转发（`proxy`）、直连重定向（`redirect`）以及网盘/STRM 场景的 302 透传（`directRedirect`）；支持配置主备多条推流线路；对限制单次查询条数的上游可开启分页扫描（`pagedScan`，每批 200 条）。

### 多用户与权限控制
- **本地普通用户与独立进度**：无需在上游开子账号，网关层即可创建普通用户，通过本地 SQLite（`mappings.db`）独立记录播放进度、已播放状态与收藏，与上游公用账号互不干扰。
- **节点授权与首页库隐藏**：可限制每位普通用户允许访问的上游服务器；支持配置「全局首页隐藏库」作为默认基准，并与用户个人隐藏设置自动叠加。
- **并发限制**：支持单用户并发播放设备数限制（`max_concurrent`，默认 1，设为 0 不限）以及单上游节点最大并发数控制（`maxConcurrent`）。

### 管理面板与运维
- **自托管 Web 管理面板**：内置 Vue 3 + Tailwind CSS 管理后台（无外部 CDN 依赖），提供节点管理、用户授权、全局/个人首页库隐藏、实时在线播放会话监控与强制下线功能。
- **交互式 SSH 管理脚本**：支持服务启停、在线升级、密码重置、普通用户增删与实时日志查看。
- **平滑迁移与安全默认值**：一键脚本自动检测并迁移旧版 `/opt/emby-in-one` 配置与数据；默认以非 root 用户（UID 1000）运行，管理员密码采用加盐 scrypt 存储，内置登录限速与 SSRF 检查。

### 客户端兼容
- 兼容 Emby 官方客户端（Web / Android TV / iOS / macOS / Windows）及 Hills Lite、Infuse、Yamby、AfuseKt、VidHub、SenPlayer 等第三方客户端。
- 补齐 `/Users/{userId}/...` 与通用路由双向映射（`Resume`、`NextUp`、`PlaybackInfo`、`Episodes`、`Seasons`、`Similar`、`ThemeMedia`、`Search/Hints`），处理路径大小写差异、表单/Query 鉴权，并对部分客户端拼接的畸变直链路径做兜底还原。

> [!NOTE]
> **Windows 端 Hills Lite 直连（302 重定向）播放报 `401` / `load fail`**：系内置 `mpv` 跨主机携带本地 Token 所致，安装 8 行 `mpv` Lua 脚本即可解决，详见 [tools/hills-lite-fix/](tools/hills-lite-fix/) 或下方 [Windows 端 Hills Lite 直连播放报 401 (`load fail`)](#windows-端-hills-lite-直连播放报-401-load-fail)。

---

## 界面预览

<div align="center">

![客户端首页继续观看与进度条](docs/images/preview-1.png)
*客户端首页：跨服「继续观看」与「接下来观看」聚合（以 Hills Lite 为例）*

<br/>

![剧集单集聚合与版本详情](docs/images/preview-2.png)
*影片详情页：跨服季集聚合与多版本片源切换*

<br/>

![Web后台用户管理](docs/images/preview-3.png)
*Web 管理后台：多用户管理与服务器访问权限配置*

<br/>

![首页媒体库按需隐藏](docs/images/preview-4.png)
*Web 管理后台：首页媒体库可见性配置*

</div>

---

## 快速部署

### 方式一：Release 二进制一键脚本（推荐）

适用于主流 Linux 发行版（Debian、Ubuntu、CentOS、AlmaLinux 等）：

```bash
curl -fsSL -o release-install.sh https://raw.githubusercontent.com/Takumilove/Emby-In-One-Next/main/release-install.sh
sudo bash release-install.sh
```

脚本会自动完成以下操作：
- 识别 CPU 架构（`amd64` / `arm64` / `armv7` / `mips` / `mipsle` / `riscv64`）并下载最新 Release 静态二进制；
- 初始化 `/opt/emby-in-one-next`（若存在旧版 `/opt/emby-in-one` 则自动迁移配置与数据）；
- 生成随机管理员密码并加密写入配置；
- 注册 `emby-in-one-next.service` 开机自启；
- 安装 `emby-in-one-next` 命令（并保留 `emby-in-one` 软链接）。

### 方式二：Docker Compose

1. 创建目录并授权（容器默认以 UID 1000 运行）：
```bash
mkdir -p /opt/emby-in-one-next/{config,data}
chown -R 1000:1000 /opt/emby-in-one-next/config /opt/emby-in-one-next/data
cd /opt/emby-in-one-next
```

2. 创建 `docker-compose.yml`：
```yaml
services:
  emby-in-one-next:
    image: ghcr.io/takumilove/emby-in-one-next:latest
    container_name: emby-in-one-next
    user: "1000:1000"
    ports:
      - "8096:8096"
    volumes:
      - ./config:/app/config
      - ./data:/app/data
    restart: unless-stopped
    security_opt:
      - no-new-privileges:true
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
```

3. 启动服务：
```bash
docker compose up -d
```

### 方式三：Go 源码编译运行

需要 Go 1.23+ 与 C 编译工具链（用于编译内置 SQLite CGO）：

```bash
git clone https://github.com/Takumilove/Emby-In-One-Next.git
cd Emby-In-One-Next
mkdir -p config data
go run ./cmd/emby-in-one-next
```

### 访问入口

- **Emby 客户端连接地址**：`http://<服务器IP>:8096`
- **Web 管理后台**：`http://<服务器IP>:8096/admin`
- **默认管理员用户名**：`admin`
- **初始密码**：一键脚本安装结束时会在终端输出；手动部署首次启动会自动生成，如需重置可通过 SSH 管理菜单操作。

---

## 运维与管理

在终端运行以下命令打开交互式管理菜单：

```bash
emby-in-one-next
# 或使用兼容别名
emby-in-one
```

常用菜单项覆盖：
- 服务启动、停止、重启与状态查看（自动识别 systemd 或 Docker Compose）；
- 一键更新到最新 Release（保留配置与数据库）；
- 查看或重置管理员用户名与密码；
- 命令行快速增删普通用户；
- 实时查看最近 50 行日志；
- 卸载服务（可选保留配置与数据）。

---

## 配置参考

配置文件默认位于 `config/config.yaml`，在 Web 管理后台修改绝大多数选项会立即生效，无需重启进程。

```yaml
# dataDir: "/opt/emby-in-one-next/data"    # 运行时数据目录（顶层键）

server:
  port: 8096
  name: "Emby-In-One-Next"
  # id: 首次启动自动生成，请勿手动修改
  # trustProxy: true        # 经 Nginx / Caddy / Cloudflare 等反代访问时需设为 true

admin:
  username: "admin"
  password: "your-strong-password"    # 首次启动后自动转换为 scrypt 哈希

playback:
  mode: "proxy"          # 全局默认播放模式："proxy" 或 "redirect"

timeouts:
  api: 30000                  # 单次上游 API 请求超时（ms）
  global: 15000               # 聚合请求总超时（ms）
  login: 30000                # 上游登录超时（ms）
  healthCheck: 30000          # 健康检查超时（ms）
  healthInterval: 60000       # 健康检查间隔（ms）
  searchGracePeriod: 3000     # 搜索聚合宽恕期（ms），0 表示禁用
  metadataGracePeriod: 3000   # 元数据多实例获取宽恕期（ms），0 表示禁用
  latestGracePeriod: 0        # "最新添加"宽恕期（ms），0 表示等待全部节点

proxies: []
  # - id: "proxy-hk"
  #   name: "香港节点"
  #   url: "http://user:pass@ip:port"

upstream:
  - name: "主站服务器"
    url: "https://emby.example.com"
    username: "user"
    password: "pass"
    # 或者使用 API Key:
    # apiKey: "your-api-key"
    playbackMode: "proxy"                      # proxy | redirect
    spoofClient: "none"                        # none | passthrough | infuse | custom
    streamingUrls:                             # 推流线路（[0] 为主线路，其余为备用）
      - "https://cdn.example.com"
      - "https://backup.example.com"
    followRedirects: true                      # 是否跟随上游 302 重定向
    directRedirect: true                       # 开启网盘/STRM 媒体直链 302 透传
    pagedScan: false                           # 开启分页拉取（每批 200 条，防 400）
    maxConcurrent: 3                           # 单节点最大并发播放数，0 为不限
    priorityMetadata: false                    # 去重冲突时优先采用此节点的元数据
```

---

## 多用户角色说明

| 角色 | 权限范围 | 观看历史与进度 |
| :--- | :--- | :--- |
| **管理员 (`admin`)** | 访问全部已配置节点、访问管理后台与管理 API | 与上游账号保持同步 |
| **普通用户 (`user`)** | 仅可访问管理员分配的指定服务器；禁止访问管理接口 | 保存在本地 SQLite (`mappings.db`)，与上游账号隔离 |

- **进度与状态隔离**：普通用户的观看进度、已播放标记、个人收藏在本地数据库持久化，不覆盖上游公用账号。
- **首页库可见性**：管理后台设置的「全局首页隐藏库」对全部账号生效，普通用户还可在其上叠加个人隐藏库配置。

---

## 运维与排障

### 反向代理设置 (`trustProxy`)
当服务位于 Nginx、Caddy 或 Cloudflare 之后时，建议将 `server.trustProxy` 设为 `true`，并确保反向代理**覆写**而非追加客户端 IP 请求头，避免登录防爆破限制被绕过：

```nginx
proxy_set_header X-Real-IP $remote_addr;
proxy_set_header X-Forwarded-For $remote_addr;
```

### 日志文件
- 日志默认写入 `data/emby-in-one-next.log`（单文件 10MB，自动保留 3 份轮转备份）。
- 可通过 SSH 菜单选项 `10` 查看实时日志，或在 Web 管理面板「系统日志」页下载/清空。

### Windows 端 Hills Lite 直连播放报 401 (`load fail`)
部分版本的 **Hills Lite** 在直连（302 重定向）模式下调用内置 `mpv` 时，会把网关本地账号的 `X-Emby-Token` 请求头带给上游节点，导致上游鉴权失败并返回 `401 Unauthorized`。

解决方法是在 Hills Lite 的 `mpv/scripts` 目录添加一个 8 行的 Lua 脚本，仅在目标 URL 携带上游 `api_key=` 时清空 `http-header-fields`。可直接使用仓库中的 [tools/hills-lite-fix/](tools/hills-lite-fix/) 一键脚本（运行 `install.bat` / `install.ps1` 安装，`uninstall.bat` / `uninstall.ps1` 卸载），或按以下步骤手动放置：

1. 打开 `%LOCALAPPDATA%\Packages`，进入 `Mountains.HillsLite_*` 目录下的：
   ```text
   LocalCache\Roaming\com.mountains\Hills\mpv\scripts
   ```
   （若 `scripts` 目录不存在则新建）
2. 新建 `fix_emby_token.lua`，写入以下内容：
   ```lua
   mp.add_hook("on_load", 10, function()
       local path = mp.get_property("path", "")
       if path and path:find("api_key=") then
           mp.set_property("http-header-fields", "")
       end
   end)
   ```
3. 完全退出并重启 Hills Lite 即可。

---

## 项目结构

```text
Emby-In-One-Next/
├── cmd/emby-in-one-next/                   # 程序主入口
├── internal/backend/                       # 核心网关实现
│   ├── routes.go                           # 路由注册与大小写规范化
│   ├── media.go                            # 媒体汇聚、去重与元数据择优
│   ├── media_resume.go                     # 跨服「继续观看」拉取、兜底与短缓存
│   ├── media_nextup.go                     # 跨服「接下来观看」聚合
│   ├── media_playback.go                   # PlaybackInfo 代理与多版本合并
│   ├── library_image.go                    # 图片按 tag 路由与多实例 404 回退
│   ├── streamproxy.go                      # 流媒体代理、302 透传与 HLS 重写
│   ├── playback_limiter.go                 # 在线播放会话监控与单用户并发限制
│   ├── handlers_admin_home_libraries.go    # 全局与个人首页库隐藏接口
│   ├── idstore.go                          # SQLite 虚拟 ID 与图片 tag 映射
│   ├── watch_store.go                      # 多用户独立观看进度存储
│   ├── identity.go                         # 客户端身份识别与透传处理
│   ├── ssrf.go                             # SSRF 防护与 DNS 重绑定校验
│   └── logger.go                           # 滚动日志输出
├── public/                                 # 内嵌 Web 管理面板（Vue 3 + Tailwind CSS）
├── tools/hills-lite-fix/                   # Windows 端 Hills Lite 直连 401 修复脚本（纯文本）
├── Dockerfile                              # 多阶段构建镜像定义
├── docker-compose.yml                      # Docker Compose 示例配置
├── install.sh                              # 源码编译安装脚本
├── release-install.sh                      # 预编译二进制一键部署脚本
└── emby-in-one-next-cli.sh                 # 交互式 SSH 管理菜单脚本
```

---

## 更新日志

完整版本变更请查看 [Update.md](Update.md)。

## Star 历史

[![Star History Chart](https://api.star-history.com/svg?repos=Takumilove/Emby-In-One-Next&type=Date)](https://star-history.com/#Takumilove/Emby-In-One-Next&Date)

## 免责声明

本项目仅供个人学习、技术交流与自建媒体库聚合使用，请遵守上游服务器的使用条款及当地法律法规。因使用本项目引发的上游账号风险由使用者自行承担。

## 许可证

本项目基于 [GNU General Public License v3.0 (GPL-3.0)](LICENSE) 开源。
