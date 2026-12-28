# AGENTS.md

本文件是仓库的编码与协作指南。设计细节见
`docs/superpowers/specs/2026-10-28-go-rewrite-design.md`。

## 项目结构

```text
cmd/downloader/        子命令入口（run / bot / upload / cookie / history / version）
internal/config        config.json 加载与旧 telegram.json 兼容
internal/logging       请求级 [rXXXXXXX] 日志
internal/progress      基于 context 的轻量进度通知（无 Reporter 时为 no-op）
internal/result        Status / Result / Post 契约
internal/sites         URL→站点名、Cookie 文件定位
internal/urlutil       链接提取、URL 归一化、短链展开
internal/cookies       Cookie 格式识别、导入、体检
internal/fsutil        文件名清洗、原子去重、.part 原子替换、目录构造
internal/media         扩展名推断、图片尺寸、装饰图判定
internal/httpclient    utls Chrome 客户端、Cookie jar、重试、multipart
internal/history       JSON 下载历史、作者/作品 ID 去重
internal/netdns        Termux DNS 解析器与 DOWNLOADER_DNS 配置
internal/termuxenv     Termux CA 证书与 ZONEINFO 环境初始化
internal/timezone      日志时区与 DOWNLOADER_TZ 配置
internal/backend/xhs       小红书解析与下载
internal/backend/douyin    抖音图文/视频解析与下载
internal/backend/generic   通用网页抓取（支持注入额外媒体候选、YouTube 社区帖子）
internal/backend/coolapk    酷安图文与实况图解析与下载
internal/backend/ytdlp     yt-dlp 探测与下载
internal/douyinsign    a_bogus / SM3 / web signature 移植（Apache-2.0）
internal/xhssign       小红书 web XYW 签名与分设备指纹（Apache-2.0）
internal/dispatch      路由
internal/telegram      bot 长轮询、白名单、上传规划、转码
internal/tgapi         Telegram Bot API multipart 客户端
```

## 主链路

```text
cmd/downloader
  → dispatch.Dispatcher       按站点路由，并为每个链接开启 [rXXXXXXX] 日志作用域
      ├─ xhs / douyin         Cookie 必需；抖音短链先展开再分流图文/视频
      ├─ coolapk              酷安：复用通用抓取，实况视频经 App API 注入候选
      ├─ ytdlp                bilibili（含主页批量）/ youtube / instagram / twitter
      ├─ generic              YouTube 社区帖子 /post/<id>（解析 ytInitialData 图片）
      └─ generic              其余网页：先尝试 yt-dlp，失败/无媒体时回退 generic
  → result.Result{Status, Message, Posts}   所有后端统一返回
  → telegram.Bot             消费 Posts，规划上传/转码，经 tgapi 回传
```

- 后端只把本次新写入或覆盖的文件放进 `Post.Files`；`skipped` 不填，
  `partial` 只填成功项。bot 直接消费 `Posts`，不扫描 `download/` 做前后 diff。
- 状态优先级：新增 > 失败 > 已存在 > 被过滤；缺 Cookie、请求失败、解析失败
  必须返回 `failed`。
- 站点识别集中在 `internal/sites`，路由集中在 `internal/dispatch`；新增站点
  优先改这两处，不要在入口里加分支。白名单外站点在 `dispatch` 中先调用
  yt-dlp，失败或无媒体再回退 generic；两者都未成功时保留 yt-dlp 的失败结果。
- 进程启动在 `cmd/downloader/main.go` 依次执行 `termuxenv.ConfigureDefault`、
  `timezone.ConfigureDefault`、`netdns.InstallDefault`，再安装默认 logger。
  `ZONEINFO` 必须先于时区加载完成配置，不要任意调整这段初始化顺序。

## 常用命令

```bash
# 构建与测试（所有 Go 命令都使用 CGO_ENABLED=0）
CGO_ENABLED=0 go build -o dl-go ./cmd/downloader
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go vet ./...

# 单个包 / 单个测试
CGO_ENABLED=0 go test ./internal/backend/xhs
CGO_ENABLED=0 go test ./internal/dispatch -run TestDispatchDouyinNoteAndVideo -v

# 静态检查
golangci-lint run

# 本地验证发布配置（需安装 goreleaser v2）
goreleaser check
goreleaser release --snapshot --clean

# 安装脚本语法检查
bash -n install-dl-go.sh
```

单元测试必须离线：使用 `httptest.Server` 与 `testdata/` 中的脱敏 fixture，
不访问真实站点。

## 发布

发布由推送 `v*` tag 触发 `.github/workflows/release.yml` + GoReleaser 完成；
版本号通过 ldflags 注入，不需要手工改代码里的常量。

```bash
# 1. 确认 main 干净且与远端同步（或先把改动合入 main）
git switch main
git pull --ff-only
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go vet ./...
goreleaser check

# 2. 打附注标签并推送，tag 即发布触发条件
git tag -a v0.1.1 -m "v0.1.1"
git push origin v0.1.1

# 3. 确认工作流与 Release 产物
gh run list --workflow release.yml --limit 3
gh run watch <run-id> --exit-status
gh release view v0.1.1 --json tagName,isDraft,isPrerelease,assets
```

预期产物为 `linux/arm64`、`linux/amd64`、`darwin/arm64`、`darwin/amd64`、
`windows/amd64` 五个平台包，以及 `checksums.txt`。tag 带预发布后缀（如
`v0.1.1-rc.1`）时 GoReleaser 会自动标记为 prerelease。

不要删除已发布的 tag 来回滚：产物可能已被缓存。需要修正时发布新的补丁版本。

## HTTP 客户端

- https 使用 `utls` 模拟 Chrome ClientHello，默认 HTTP/2；ALPN 未协商 h2 时
  自动回退 HTTP/1.1。UA 必须与指纹版本一致：xhs、douyin 与短链展开使用
  `Chrome133`，generic 使用 `Chrome120`。抖音 `a_bogus` 签名覆盖 UA，修改
  指纹或 UA 时需同步检查 `internal/douyinsign`。
- 经 `Options.Proxy` 的 HTTPS 走标准库 TLS + HTTP/1.1，不套用 utls 指纹
  （Go 的 `DialTLSContext` 对代理 CONNECT 隧道不生效）。
- 酷安 App API 是一个例外：同一 Chrome120 客户端，但请求显式携带 Dalvik
  App UA 与 `X-App-Token` 等专用头（`internal/backend/coolapk`），模拟的是
  安卓客户端而非浏览器。
- 小红书请求必须保持 Chrome133 UA/TLS、`Sec-Ch-Ua`/`Sec-Fetch-*` 与
  `x-s-common` 指纹一致；设备指纹按 `a1` 派生。登录失效或风控验证页必须
  立即停止后续请求并提示刷新 Cookie。

## 关键约束

- **Go 版本**：`go 1.27`；构建、测试、发布一律 `CGO_ENABLED=0`。
- **平台**：`linux/arm64`（Termux 主目标）、`linux/amd64`、`darwin/arm64`、
  `darwin/amd64`、`windows/amd64`；不新增需要 CGO 的依赖。
- **主流程不依赖 Python**：`yt-dlp`、`ffmpeg`、`heif-convert` 只能通过
  `exec.CommandContext` 调用；缺失时降级或返回 `failed`，不得 panic。
  `heif-convert` 来自 Termux 的 `libheif-progs`，用于正确组装分块 HEIC/AVIF。
- **HEIC/AVIF 两阶段转码**：先用 `heif-convert`（libheif）正确组装原图
  得到完整 JPEG，再检查宽高与体积，后续缩放/压缩必须以这份 JPEG 为输入，
  不得再次解码原始 HEIF/HEIC，让某个 `hvc1` 图块覆盖正确产物。回归测试见
  `TestPreparePhotoHEICRechecksConvertedDimensions`。
  只有 stderr 明确指出 `ipco` 子盒数量超过 libheif 安全限制时，才用
  `--disable-limits` 重试一次，不能对所有图片默认关闭限制；回归测试见
  `TestPreparePhotoHEICRetriesChildBoxLimit`。
- **数据目录**：`--data-dir` > `DOWNLOADER_HOME` > 当前工作目录；
  `download/`、`cookies/`、`history.json`、`config.json` 都相对于数据
  目录。`--data-dir` 只接受写在子命令之前。
- **输出布局**：`download/<site>[/<author>]/<标题>_<ID>/` 或
  `download/<site>[/<author>]/<标题>.<ext>`。
- **历史去重**：抖音/小红书/Bilibili/YouTube 按“站点 + 作品 ID（Bilibili 为
  BV 号）”记录到 `history.json`，作者 ID 单独留档；文件按角色关联，改名
  或本地文件删除都不重下，历史记录完整即跳过，只有 `-f` / `/force` 才重新
  下载，大小只留档、不作为重下依据；`/resend` 只上传本地仍存在的文件。
- **用户批量下载**：抖音/小红书/Bilibili 主页链接直接接入 run/bot；默认每次
  处理抖音/Bilibili 50 个、小红书 20 个未跳过作品，按平台顺序（通常新到旧）
  分页，保存续传游标，并限速。
- **Telegram 限制**：文件 ≤50MB、照片 ≤10MB、普通相册每组 ≤10 项且按相册
  请求总体积约 49MiB 分组；超限视频按 45MiB 目标切成可播放时间片，超限片段
  继续细分，仍超限则跳过。切分片段逐个独立视频发送，每个片段 caption 都带
  完整说明、`分段 i/n` 与时间范围，不能让单条消息失败中断整批。
- **失败重传**：`/reupload [链接]` 重传 bot 进程内上传失败产物；`/resend
  <链接或路径>` 强制重新上传本地已有文件，不重新下载；`/force` 强制重新
  下载；上传失败记录不持久化，重启后需重发链接。
- **Caption 约定**：小红书/抖音/Bilibili/YouTube 附带作者平台号标签（数字
  开头的作者名用 `author_` 前缀、平台号用 `id_` 前缀）；所有站点 caption
  内容行中的 `#` 统一显示为 `$`，标题字段/目录名/历史记录保持原文。
- **凭据保密**：Cookie、`config.json`、`download/` 不提交、不打印 Cookie
  值或 bot token（错误信息也要脱敏）。
- **许可证**：整体 MIT；`internal/douyinsign/`、`internal/xhssign/` 保留
  Apache-2.0 文件头与许可文件，`internal/backend/xhs/xrap.go` 保留 MIT 来源
  声明，根目录维护 `NOTICE`。
- **行为基线**：与 Python 仓库 commit `1a4f129` 对齐；改变用户可见行为时
  在 README 或设计文档中说明。
