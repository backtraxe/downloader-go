# downloader-go

`download-bot` 的 Go 重写版：单个静态二进制，面向 Termux，支持小红书、抖音、
通用网页与 yt-dlp 站点下载，并可选作为 Telegram 机器人把结果回传。

主流程不依赖 Python；`yt-dlp`、`ffmpeg` 与 `heif-convert` 作为外部命令按需调用。

## Termux 安装

```bash
pkg install curl tar
curl -fsSL -o install-dl-go.sh \
  https://raw.githubusercontent.com/backtraxe/downloader-go/main/install-dl-go.sh
bash install-dl-go.sh
```

脚本会识别 `aarch64`、下载 `linux/arm64` Release、校验 `checksums.txt` 中的
SHA256，并安装到 `$PREFIX/bin/dl-go`（无写权限时安装到 `~/bin`）。

常用选项：

```bash
# 指定数据目录（写入 ~/.bashrc 与 ~/.zshrc 的 DOWNLOADER_HOME）
bash install-dl-go.sh --data-dir "$HOME/dl-go-data"

# 指定版本
DOWNLOADER_VERSION=v0.1.0 bash install-dl-go.sh

# 从 Python 版迁移：复制 cookies/ 与 config.json，
# 新目录没有 download/ 时符号链接到旧目录的 download/
bash install-dl-go.sh --data-dir "$HOME/dl-go-data" \
  --migrate-from "$HOME/old-dl-go-data"
```

脚本最后会检查 `yt-dlp`、`ffmpeg` 与 `heif-convert`，缺失时提示
`pkg install yt-dlp ffmpeg libheif-progs`，并打印 `dl-go version`。

### Termux DNS

Termux 没有 `/etc/resolv.conf`，纯 Go 的 DNS 解析器会退回
`127.0.0.1:53` / `[::1]:53`，表现为 `lookup ... connection refused`，
即使 `curl` 能正常访问。`dl-go` 在 Termux 上会自动改用直连公共 DNS
（`1.1.1.1`、`223.5.5.5`、`8.8.8.8`）。

需要指定 DNS 时：

```bash
DOWNLOADER_DNS=223.5.5.5:53 dl-go bot
DOWNLOADER_DNS=1.1.1.1:53,8.8.8.8:53 dl-go bot
DOWNLOADER_DNS=off dl-go bot      # 保留系统解析器
```

Termux 的 CA 证书在 `$PREFIX/etc/tls/`，不在 Go 默认查找的路径里。
Termux 的 CA 证书在 `$PREFIX/etc/tls/`，不在 Go 默认查找的路径里。
`dl-go` 启动时会在环境变量为空时自动设置 `SSL_CERT_FILE` /
`SSL_CERT_DIR`，避免 `x509: certificate signed by unknown authority`；
启动前已自行 export 的值会保留。

日志时间默认使用 `Asia/Shanghai`（`+08:00`）。需要改时区时：

```bash
DOWNLOADER_TZ=UTC dl-go bot
DOWNLOADER_TZ=Asia/Tokyo dl-go bot
DOWNLOADER_TZ=Local dl-go bot     # 跟随系统 TZ
```

## 命令

全局 `--data-dir` 必须写在子命令之前。

```bash
dl-go version                    # 版本信息
dl-go run [-f]                   # 从 stdin 逐行读取链接/分享文案；-f 强制重下
dl-go                            # 不带子命令时等同 run
dl-go bot                        # 启动 Telegram 长轮询机器人
dl-go upload <path> [--caption TEXT]   # 把文件或目录回传到配置的 chat_id
dl-go cookie import <site>       # 从 stdin 导入 Cookie 到 cookies/<site>.txt
dl-go cookie check [sites...]    # 离线检查 Cookie 必需键
```

向 bot 直接发送链接或带链接的分享文案即可下载；一条消息内的多个链接依次处理。
发送 `/force <链接>` 可强制重新下载已存在的历史内容并回传，`/force` 后也可换行
写链接；`/forceable` 等普通文本不会触发强制下载。
酷安页面把 `.jpg.m.jpg` 压缩图归一化成原始 `.jpg`；实况图还会经酷安 App API
解析出对应视频并一并保存，解析不到时只下载图片，不影响结果。

bot 的 `getUpdates` 失败后会按 5、10、20、40、60 秒逐步退避，成功后恢复正常
轮询。上传遇到明确的瞬时网络错误时最多自动重试一次，HTTP 参数错误、Cookie
或权限问题不重试。终端会为每条链接记录下载耗时、上传耗时及成功/失败/跳过
数量，聊天回复也会区分“全部回传”“部分回传成功”和“上传失败”。

`bot` 与 `upload` 使用数据目录中的 `config.json`。首次运行 `bot` 时会生成模板，
填入 `telegram` 段的 `bot_token`、`chat_id`、`allowed_users` 后重新运行。

## Telegram 配置

配置文件路径为 `<data-dir>/config.json`，完整模板如下：

```json
{
  "telegram": {
    "bot_token": "在此填入 @BotFather 给的 token",
    "chat_id": 0,
    "allowed_users": [],
    "process_message_ttl_seconds": 10,
    "delete_incoming_messages": false
  }
}
```
```

- `bot_token`：向 @BotFather 申请，勿提交或分享给他人。
- `chat_id`：回传目标，支持数字 ID（如 `-1001234567890`）或频道用户名
  字符串（如 `"@channel"`）。
- `allowed_users`：允许使用机器人的用户数字 ID 数组，如 `[123456789]`；
  空数组表示拒绝所有私聊/群聊用户，频道帖子不受白名单限制。
- `process_message_ttl_seconds`：机器人过程提示消息的自动删除时间，默认
  `10` 秒；设为 `0` 关闭。不删除相册、视频等媒体消息。
- `delete_incoming_messages`：是否删除你发送的链接消息，默认 `false`。设为
  `true` 时，所含链接全部处理完毕后，按同一个 TTL 异步删除用户原消息；
  `/force` 消息同样支持。无链接或未授权消息不删除。群聊/频道需要 bot
  有删除权限，权限不足时只记录日志，不影响下载上传。

修改配置后需要重启 `bot`。兼容旧版 `telegram.json`：仅在 `config.json`
不存在时读取，其内容是上述 `telegram` 段本身。

## 数据目录

解析顺序：`--data-dir` > `DOWNLOADER_HOME` 环境变量 > 当前工作目录。

```text
<data-dir>/
  config.json        Telegram 配置（不要提交）
  cookies/<site>.txt Cookie（不要提交）
  download/<site>[/<author>]/...   下载产物
```

`download/`、`cookies/` 与 `config.json` 均相对于数据目录解析。

## 小红书频率控制

小红书笔记页面请求之间会随机等待 2–5 秒，单条笔记的媒体文件并发下载为 2；
请求笔记本页面时携带 Cookie，下载图片/视频直链时不携带 Cookie，用于降低
触发风控的概率。

小红书已把无登录态的笔记内容访问置于登录墙后（设备 Cookie 会被 302 到
`/login`），因此 Cookie 必须来自**已登录的浏览器**并保留 `web_session`：
导入与运行时都原样透传登录态，`cookie check` 要求 `a1`、`webId` 与
`web_session` 齐备。为控制账号风险，建议使用小号导出 Cookie。

## 外部依赖

| 命令 | 用途 | 缺失时 |
| --- | --- | --- |
| `yt-dlp` | bilibili / YouTube / Instagram / Twitter 等站点 | 返回 `failed` 并提示安装 |
| `ffmpeg` | WebP 预览、大图与大视频压缩 | 降级为 document 或跳过 |
| `heif-convert` | 正确组装 HEIC/HEIF/AVIF 图像及分块图 | 降级为 document，记录转换失败原因 |

```bash
pkg install yt-dlp ffmpeg libheif-progs
```

## 转码日志

图片转换与视频压缩会记录开始、完成/失败及耗时；视频压缩期间每 5 秒
输出一次进度，包含已处理时长、百分比、编码速度和当前产物体积。Bot
处理链接时，这些日志与下载、上传日志共用同一个请求 ID，便于串联排查。

## HEIC 转码诊断
## HEIC 转码诊断

HEIC/AVIF 先用 `heif-convert` 转成完整 JPEG；如果仍超出 Telegram 限制，
后续缩放/压缩只处理这份 JPEG，不再解码原始 HEIF。转换失败的图片会按文件
发送并记录原因。

遇到 libheif 默认的 `ipco` 子盒数量上限（100）时，仅针对这一明确错误使用
`heif-convert --disable-limits` 重试一次，其他转换仍先使用默认安全限制。
该重试会关闭此次转换的全部 libheif 安全限制，可能放大恶意文件造成的内存或
CPU 消耗风险。

需要排查转换内容时，可在启动前设置 `DOWNLOADER_KEEP_TRANSCODES=1`：

```bash
DOWNLOADER_KEEP_TRANSCODES=1 dl-go bot

# 或单独上传文件
DOWNLOADER_KEEP_TRANSCODES=1 dl-go --data-dir /path/to/data upload /path/to/image.heic
```

此时会保留转换后的 JPEG，日志会给出它的实际路径。默认不保留临时文件，
避免占用空间。该开关只用于诊断，排查后请退出 bot、取消环境变量并删除
产生的临时图片：

```bash
unset DOWNLOADER_KEEP_TRANSCODES
```

## Release 平台

| 平台 | 归档 |
| --- | --- |
| linux/arm64（Termux 主目标） | `.tar.gz` |
| linux/amd64 | `.tar.gz` |
| darwin/arm64、darwin/amd64 | `.tar.gz` |
| windows/amd64 | `.zip` |

每个 Release 附带 `checksums.txt` 以及 `LICENSE`、`NOTICE`。可从
[Releases](https://github.com/backtraxe/downloader-go/releases) 手动下载。

## 开发

```bash
CGO_ENABLED=0 go build -o dl-go ./cmd/downloader
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go vet ./...
```

推送 `v*` tag 会触发 GitHub Actions 与 GoReleaser 发布多平台产物。

## 许可证

整体以 MIT 许可证发布，见 [LICENSE](LICENSE)。`internal/douyinsign/` 移植自
Apache-2.0 授权的 [Evil0ctal/Douyin_TikTok_Download_API](https://github.com/Evil0ctal/Douyin_TikTok_Download_API)，
相关文件保留原始声明；详见 [NOTICE](NOTICE)。
