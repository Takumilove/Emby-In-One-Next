# Hills Lite 直连播放 401 修复脚本

用于解决 Windows 端 **Hills Lite** 连接聚合网关并以直连（302 重定向）模式播放视频时，出现 `load fail` / `HTTP 401 Unauthorized` 的问题。

## 问题原因

Hills Lite 在调用内置 `mpv` 播放直连地址时，会把聚合网关签发的本地 `X-Emby-Token` 请求头带给上游服务器，上游校验 Token 不匹配后会直接返回 `401 Unauthorized`。

## 安装方法

### 方式一：脚本一键安装

- 双击运行本目录下的 `install.bat`，或在 PowerShell 中执行：
  ```powershell
  powershell -NoProfile -ExecutionPolicy Bypass -File .\install.ps1
  ```
- 提示成功后，**完全退出并重启 Hills Lite** 即可。

### 方式二：手动安装

1. 打开 `%LOCALAPPDATA%\Packages`，找到 `Mountains.HillsLite_*` 目录。
2. 进入 `LocalCache\Roaming\com.mountains\Hills\mpv\scripts`（若 `scripts` 不存在则新建）。
3. 将本目录下的 `fix_emby_token.lua` 复制进去，重启 Hills Lite。

## 卸载方法

- 双击运行 `uninstall.bat`，或执行 `.\uninstall.ps1` 即可移除 `fix_emby_token.lua`。

## 脚本原理

`fix_emby_token.lua` 是一个 8 行的 `mpv` Lua 钩子脚本，仅在播放路径包含上游 `api_key=` 时清空客户端注入的 `http-header-fields`：

```lua
mp.add_hook("on_load", 10, function()
    local path = mp.get_property("path", "")
    if path and path:find("api_key=") then
        mp.set_property("http-header-fields", "")
    end
end)
```
