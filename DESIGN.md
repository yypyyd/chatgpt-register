# 设计说明

## 系统边界

本项目是单实例 Go 管理服务：Gin 提供受 Bearer token 保护的 API 和静态管理页面，GORM/SQLite 保存邮箱、注册账户与设置，后台生产器和邮箱认证调度器执行长任务。

## 关键设计决策

### 持久化邮箱认证

邮箱批量认证由 `internal/mailverify` 在服务端执行，数据库状态承担持久队列职责。浏览器只提交命令和轮询列表，不再持有任务生命周期。服务启动时恢复遗留的 `verifying` 记录。

### 批量删除

邮箱和账户分别提供集合级 `DELETE` 接口。前端执行双重确认；账户生产任务运行时后端拒绝全部删除，避免破坏正在执行的任务。

### OAuth 重试

`invalid_grant` 等确定性 refresh token 错误立即失败；网络错误、HTTP 429/5xx 和 OAuth 临时错误最多重试三次。Outlook 在并发时偶尔会把临时节流表现为普通 IMAP `AUTHENTICATE failed`，因此令牌刷新成功后的 IMAP 拒绝也会重新换取令牌后短暂重试。这样既保留抗瞬时故障能力，也避免无效 refresh token 额外等待固定退避。

### Graph 与 IMAP 双协议取件

`internal/mailfetch` 首先请求 Microsoft Graph `.default`。Graph 刷新成功时使用 Graph 邮件文件夹接口；遇到旧式 Outlook 刷新令牌特有的 `AADSTS90023` 时，改为不传 `scope`，再根据授权范围选择 Outlook IMAP XOAUTH2。认证不是只检查令牌端点：Graph 会读取收件箱文件夹，IMAP 会完成 XOAUTH2 登录和 `NOOP`。

IMAP 读取固定使用 TLS 993 和最低 TLS 1.2，读取 `INBOX`，并通过 `LIST` 的 `\Junk` 属性发现垃圾邮件目录（兼容 `Junk` / `Junk Email`）。列表只取信封头，正文按需通过 UID FETCH 获取；对外 ID 使用 `imap:<base64-folder>:<uid>` 的不透明格式，MIME 正文限制为单个文本部分最多 8 MiB。访问令牌连同协议类型缓存在内存中，不写入数据库或日志。

### 三格式凭据导出

下载接口通过显式 `format` 参数区分 ChatGPT 网页会话（`web`）、Sub2API 与 CLIProxyAPI（CPA），缺省保持原有 Sub2API 格式以兼容旧客户端。网页会话导出包含 ChatGPT/OpenAI 域 Cookie、Cookie Header、注册 UA 和地区，单账号直接返回 JSON，多账号返回 ZIP；CPA 使用其 auth-dir 所需的扁平 `type=codex` JSON，并从 access token 的 JWT `exp` 生成 RFC3339 `expired`。文件名统一过滤路径分隔符，避免压缩包路径穿越。

注册流程只获得 ChatGPT 网页会话 access token，因此 CPA 导出的 `refresh_token` 和 `id_token` 为空。网页生图使用结构化 Cookie 恢复 ChatGPT 会话，不把 access token 直接当作 `api.openai.com/v1` 的 API 凭据。

### ChatGPT 注册引擎与网页会话持久化、测活

ChatGPT 注册只走纯协议引擎（`codexreg/protocol.go`）：bogdanfinn tls-client 以当前仓库可用的最新 Chrome TLS/HTTP2 指纹（现为 `chrome_146_PSK`）直连 chatgpt.com → `/api/auth/csrf` → signin/openai → auth.openai.com `/api/accounts/authorize` → 邮箱 OTP 校验（含一次重发重试）→ 新账号走 `/api/accounts/create_account` 补全姓名/生日 → 跟随 callback 302 回 chatgpt.com → `/api/auth/session` 取 access token。OTP / create_account 等关键账户动作通过 Node 假浏览器执行 OpenAI 官方 Sentinel SDK 现场签发 token：伪造 Windows Chrome 146 的 DOM/UA/屏幕，SDK 的 `fetch` 全部回调到同一条 tls-client（含隐藏 iframe 的 `POST /backend-api/sentinel/req`）。不开 Chromium。本地拼接的 `gAAAAAB…~S` 伪 token 会被拒绝，SDK 失败即注册失败，没有伪造回退。假浏览器还必须让官方 SDK 的 Session Observer 看到真实的页面停留与键鼠事件、并让 dx 环境探针（`t`）完整跑完，否则同步建号成功，约 6–16 分钟后 AT 会被全局 `token_revoked`；因此 OTP 页与资料页会先停留并合成输入，`so` 为空快照或 `t` 崩溃时注册直接失败关闭。注册后的真实探针复用同一 `oai-did` 与 UA。`cf-mitigated: challenge` 响应映射为 ErrIPBlocked，`/log-in/password` 落点映射为 ErrAccountTaken，`registration_disallowed*` 映射为 ErrTermsRejected。

ChatGPT 登录态的边界是 Cookie，会话接口返回的 access token 只是短期派生凭据。注册结束前把 ChatGPT/OpenAI 域 Cookie 的 name/value/domain/path/expiry/httpOnly/secure/sameSite 元数据保存到 `auth_data.cookies`（从协议客户端 cookie jar 导出）。不允许只拿到 token、没有完整 Web Session 的账号进入库存。

新版将测活拆成两个独立边界：`account_credential_status` 表示 refresh token/Web Session 能否产生新 AT，`access_token_status` 表示当前 AT 是否真正被 ChatGPT backend-api 接受。测活使用 `internal/chatgptauth.Service`：在同一稳定代理会话上用 RT 或 Cookie 换新 AT，校验 JWT `iat/jti/email/chatgpt_user_id/account_id/exp`，然后 POST `/backend-api/conversation/init`。导出不走这条链路。只有 2xx 进入 `valid`；401 `token_revoked/invalid_access_token/token_expired` 为明确失效；403/429/5xx/超时为 `unknown`，不能显示绿色也不能删号。

ChatGPT 网页注册本身不签发 refresh token，因此注册完成条件是：真实 Sentinel SDK token、完整 Web Session、以及注册时 AT 的真实 backend-api 探针均成功。系统不伪造 RT，也不把第二次非交互 Codex OAuth 当作注册步骤；若记录含合法 RT则刷新管线优先使用并原子轮换，否则使用 Web Session。Web Session 无法产生可验证的新 AT 时明确标记 `needs_relogin`，不再导出旧 AT。

同账号刷新使用进程内 per-account mutex，数据库写入再用 `credential_version` CAS；OAuth 返回新 RT 时，AT/RT/ID token 与验证元数据在同一条 SQLite UPDATE 中原子替换。已标记 revoked 的 AT 指纹重复出现时直接拒绝，只有凭据值变化且真实探针成功才能重新标绿。导出不刷新、不探针：已撤销、需重新登录或 JWT 已过期的号不进文件，其余号直接写出库存里的 access token 与网页 Cookie，并只把写出的号标记出库。测活仍按上面的刷新与探针更新状态。

### 独立 Adobe 注册（Firefly 免费额度）

Adobe 注册与 ChatGPT、Grok 完全隔离：独立数据表 `adobe_registrations`、独立浏览器包 `internal/adobereg`、独立生产器 `internal/adobeproducer`、独立处理器 `handlers/adobe.go`、独立路由前缀 `/api/adobe/*` 与独立页面 `static/adobe.html`+`adobe.js`。不复用 Grok 的模型、路由或前端状态，也不共享浏览器二进制（使用独立 rod 目录 `browser-adobe`）。

注册目标是 Adobe 账号（免费即可用 Firefly 的免费生图/生视频额度）。浏览器流程：打开 `account.adobe.com` → 进入「创建账号」表单填邮箱+随机密码 → 第二步填姓名/生日/地区（默认 US）→ 提交创建 → 打开 Firefly 触发「验证身份」邮箱验证码页 → 自动取码填入。验证码复用现有邮箱池（`mailfetch` + `Mailbox` 凭据）：生产器按 `since` 时间轮询邮件，用发件人/主题/正文特征（`adobe`/`firefly`/`verification code` 等）筛出 Adobe 邮件并提取 6 位数字码；每条 Adobe 记录独立保存所用 `mailbox_id`。日志与列表接口都不输出验证码和 Cookie 明文。

注册成功后把 Adobe 登录会话（全量 Cookie + localStorage/sessionStorage）序列化进 `auth_data`（`json:"-"`，列表接口一律清空）。导出接口 `/api/adobe/download` 仅对已注册且有会话数据的记录开放，支持三种格式，导出即出库：

- `string`：浏览器 Cookie 头字符串 `k=v; k=v; ...`（单账号 `.txt`，多账号 `.zip`）。
- `json`：单个 Adobe 的 Cookie JSON 对象（含 `cookie_string`、`cookies_map`、带元数据的 `cookies` 数组、`storage`；单账号 `.json`，多账号 `.zip`）。
- `array`：多个 Adobe 批量导出的 Cookie 数组，始终单个 `.json` 文件。

生命周期与 Grok 一致：并发受全局 `max_concurrency`（默认 1）约束，代理使用各渠道独立配置，无头由 `adobe_headless` 控制；服务启动时把残留的 `registering`/`waiting_code` 记录回收为 `register_failed`，可重新注册。API 提供的 session 原样绑定单次注册尝试；Adobe 注册后自检及 Grok 的 OAuth 交换沿用已分配代理与截止时间。认证代理日志记录本地桥入口和不含凭据的上游地址，避免把 `127.0.0.1` 误认为直连。

### 渠道独立代理与 API 提取

`internal/proxypool.Manager` 在单实例中共享，内部按 chatgpt/grok/adobe/leonardo 维护独立缓存、并发提取状态及错误退避。设置键为 `proxy_<channel>_{enabled,source,api_url,list}`，由受鉴权的 `/api/proxy/channels` GET、`/api/proxy/channels/:channel` PUT 与 `/:channel/test` POST 管理。保存采用事务；通用 settings 接口不接受代理配置写入，也不返回历史渠道的代理凭据。首次启动将旧全局配置按历史有效行为复制到四个渠道，内部迁移标记防止重新覆盖。

任务获得并发及错峰名额后再申请代理。API HTTP 请求不使用环境代理，限制超时、响应体大小与重试次数，解析文本中的 URL 或 host:port:user:pass，严格校验并去重。每个 API 条目只分配一次，管理器登记已分配会话以防跨渠道重复使用；API 返回的认证字段、地区和 session 不再被生产器改写。旧独立列表保留轮转及 BestGo 任务 session 行为。

未分配结果最多缓存 30 秒。`sessTime` 为上游轮换分钟数，已知窗口以请求发出时间保守估算并减去 30 秒余量；不足以覆盖本次流程预算的代理不分配，已分配会话通过 context 截止时间限制后续网络操作。GPT 的预算为 8 分钟，其余渠道至少预留 5 分钟，并同样受窗口截止限制。供应商的实际起算点仍需实测确认。配置修改会丢弃旧配置的未分配及在途提取结果，已有任务继续使用分配时的代理。API 失败不会切换直连，返回内容仅映射预定义错误，白名单错误提供明确说明且不回显凭据。

## 已知限制

- 面向单实例 SQLite 部署，不提供分布式任务锁。
- 全部删除是不可恢复操作，依赖数据库备份进行灾难恢复。
- 邮箱验证错误当前不作为结构化字段展示。
- IMAP 路径面向 Outlook OAuth，不支持密码登录或任意用户指定的 IMAP 主机；一次会话的网络操作受 20 秒截止时间约束。
- ChatGPT 协议注册依赖官方 Sentinel SDK 与 dx 程序的当前版本：OpenAI 改版后需用 `scripts/lab/` 里的对拍工具（`lab_driver.js`、`t_cmp.py`）重新核对 `so/t`，否则可能再出现“建号成功、数分钟后 `token_revoked`”。
- 文本宽度模型（`font_metrics.js`）对 Palatino、Verdana、Georgia、Impact、Courier New 等少数字体只有近似值；TLS 指纹声称 Chrome 146，JA4 c 段与本机 Chrome 154 不同属预期。

## 安全边界与威胁模型

- **授权边界**：重新认证和全部删除接口全部位于现有 `/api` 鉴权组内，未登录请求不能触发后台任务或删除数据。
- **破坏性操作**：前端使用两次确认降低误触风险；账户生产任务运行时，后端以 `409 Conflict` 拒绝全部删除。
- **敏感信息**：后台调度日志只记录任务 ID 和数据库错误，不输出邮箱密码、refresh token 或 access token。
- **ChatGPT 会话秘密**：Cookie value 与 access token 都只存在数据库 `auth_data` 和受鉴权下载响应中；列表、日志、测活状态接口不返回明文。网页导出不附带代理密码或数据库中的账户密码。
- **IMAP 安全边界**：服务器地址固定为 `outlook.office365.com:993`，启用证书校验和 TLS 1.2 下限，避免用户输入形成 SSRF；XOAUTH2 响应和服务器认证挑战均不写日志。
- **页面渲染**：现有列表使用模板字符串生成静态结构，来自 API 的文本字段继续统一经过 `esc()` 转义。本次没有新增未经转义的动态 HTML。
- **已知风险**：管理员凭据被盗后仍可执行不可恢复的全部删除；应依赖强管理员密码、HTTPS 与数据库备份降低风险。

## 变更历史

### 2026-10-17 - 按渠道拆分代理并支持 API 提取

新增六个独立开关、来源和 API 配置及页面标签。注册、注册后自检、GPT 测活备用代理、Grok OAuth 补换与 gptlive 工具改为读取对应渠道。添加代理分配并发、配置热更新、失败关闭、旧配置迁移、认证代理探测及页面草稿隔离验证。

### 2026-09-30 - GPT 并发跟随设置，不再强制 2 路

**变更内容**：去掉 `maxChatGPTConcurrency = 2`。GPT 生产按系统设置「最大并发数」执行，相邻任务仍按「注册错峰间隔」错开启动。

**变更理由**：设置填 6 时页面仍只有 2 个在跑。机器和协议路径都能承受更高并发，2 路是旧的硬限制。

**影响范围**：`internal/producer`、设置页说明。

### 2026-09-29 - 导出不再在下载时刷新或探针

**变更内容**：`/api/download` 只按库存状态过滤。已撤销、需重新登录、JWT 已过期的号不进文件；其余号直接导出库里的 access token 和网页 Cookie。测活接口仍走代理刷新和 `conversation/init` 探针。

**变更理由**：下载请求里对每个号做住宅代理刷新和探针，一批号要等几分钟到十几分钟。注册后短时间 `token_revoked` 已在注册链路修复，出库不必再同步复检。

**影响范围**：`internal/handlers` 的下载接口、账号页导出提示。测活与启动迁移不变。

### 2026-09-29 - GPT 注册只保留 Node 协议签发，删除 Chromium Sentinel

**变更内容**：删除 `sentinel_hijack.go` 以及用 rod 启动 Chromium、劫持其网络来跑官方 Sentinel SDK 的路径。GPT 注册的 Sentinel 只由 `scripts/sentinel_node.js` 在 Node 假浏览器里执行官方 SDK，失败即中止，没有浏览器回退。

**变更理由**：这条 Chromium 路径已经没有任何注册调用，留着会让人以为还能切回真浏览器。用户要求只保留当前这一套全协议实现。

**影响范围**：`internal/codexreg`。Adobe / Grok 仍使用各自的浏览器注册，未改。

### 2026-09-29 - 修复注册后 token_revoked：补齐 Sentinel 会话观察器与环境指纹

**变更内容**：

- Node 假浏览器（`scripts/sentinel_node.js`）合成真人页面行为：进入验证码页/资料页时立即 `sdk.init(flow)` 并保持鼠标微漂移；OTP 页逐字输入验证码，资料页依次点击并输入姓名、年龄（含 Shift 与偶发退格），鼠标走贝塞尔轨迹，随后才取 `sdk.token` 与 `sdk.sessionObserverToken`。Go 侧新增页面停留（OTP 页 14–32 秒、资料页 12–26 秒）。
- dx 环境探针（`t`）在假环境里不再崩溃：补 `getBoundingClientRect` 文本测量（`scripts/font_metrics.js`，来自真实 Chrome 154 的逐字符宽度与行高）、`Navigator` 原型成员与 `toString` 形态（`scripts/nav_keys.js`）、真实语义的 `localStorage/sessionStorage`（含 statsig 键）、`history.length`、带小数精度的 `performance.now`。
- 请求侧对齐真实 Chrome：Sentinel SDK 与 `sentinel/req` 走 `sentinel.openai.com`；入口改为 `login_with → providers → csrf → signin(prompt=login&screen_hint=signup)`；`sec-ch-ua` 按 Chrome GREASE 算法生成且只带 3 个低熵 Client Hints；auth.openai.com 账户接口不再发 `oai-device-id/oai-language`；补 `x-openai-document-navigation-id`、`x-access-flow-invocation-id` 与 Datadog 头；HTTP/2 头顺序按请求类型取自真实 Chrome 实测（`wireheaders.go`）。
- 失败关闭：解码 `openai-sentinel-so-token`，交互后仍是空快照（0 次按键且鼠标移动 <5）则以 `sentinel_so_empty` 失败；`t` 出现 `NNN: TypeError…` 之类崩溃文本或长度异常则拒绝，注册直接失败，不再产出“注定被撤销”的号。

**变更理由**：线上新注册号约 6–16 分钟后所有 backend-api（`me`、`accounts/check`、`conversation/init`）统一返回 401 `token_revoked`，而 `/api/auth/session` 仍返回同一枚已撤销的 AT。用真实 Chrome 做消融实验：完整真人流程存活 ≥56 分钟；屏蔽 RUM/CF-JSD/ces/statsig 请求、不做 SPA 水合都仍存活；仅用 JS 填值、无真实输入事件的对照在 +7.4 分钟被撤销。结论是官方 SDK 的 Session Observer（`so`）在 window 上监听 keydown/pointermove/click/scroll/paste 等事件，零交互只会得到空快照；同时 dx 程序在旧假环境里因缺 `getBoundingClientRect` 抛 `TypeError: … reading 'bind'`，`t` 退化成约 68 字节的错误文本（真实值约 1.3–1.5 KB）。这两项在同步建号时都不会被拒，异步风控复核后才撤销 AT。

**验证**：修复前协议注册号 0/13 以上存活。修复后 P 批 6/6 在注册 +25 分钟以上仍有效，Q 批 5/5 在 +18 分钟以上仍有效（另有 1 个因代理 EOF 建号失败，不计入）；真实 Chrome 对照号 B1/X4/X7 关闭浏览器后仍存活 ≥45 分钟作为基线。

**安全决策**：仍只执行官方 SDK，不本地拼接或篡改 `p/t/so`；日志不写 token，只记按键数、移动数等统计；`SENTINEL_DEBUG_DUMP` 抓包默认关闭；分析工具放在 `scripts/lab/`，部署脚本只上传 `scripts/` 顶层文件。

**影响范围**：`scripts/sentinel_node.js`、`scripts/font_metrics.js`、`scripts/nav_keys.js`（必须随二进制一起部署到 `/usr/local/share/chatgpt-register/scripts/`）、`internal/codexreg`、`internal/proxyutil`（`WithBestGoSession`）、`cmd/gptlive`。

### 2026-09-29 - Node 窗口对齐官方 SDK getConfig，去掉自造导航头

**变更内容**：Sentinel Node 假窗口按 Chrome 可枚举属性暴露 `Object.keys(window)`（不再把 `Array`/`Promise` 等构造器算进去），`Date.toString` 固定成 en-US 的 `GMT±HHMM (Eastern Daylight Time)` 写法，补上 PDF 插件、Windows 任务栏几何、`chrome.app`、iframe `frameElement`，并把页面上 JS 能读到的 Cookie 灌进假 DOM。OTP/create_account 不再附带本地生成的 `x-openai-document-navigation-id` / `x-access-flow-invocation-id`。

**变更理由**：官方 SDK 把 `""+new Date` 和随机一个 `Object.keys(window)` 写进 `p`。构造器泄漏、中文时区名、以及页面 JS 从未产生过的导航头，都会让同步签发通过、异步复核再 `token_revoked`。

**安全决策**：仍然只使用官方 SDK 现场签发，禁止本地拼接 `p`。

**影响范围**：`scripts/sentinel_node.js`、`internal/codexreg`。

### 2026-09-28 - Sentinel 改为 Node 假浏览器跑官方 SDK

**变更内容**：不再为签发启动 Chromium。Go 用协议 TLS 拉取官方 `sdk.js`，交给 `scripts/sentinel_node.js`：Windows Chrome 146 假 DOM + 隐藏 iframe，`fetch` 全部回到 tls-client。token 仍来自官方 `SentinelSDK.token`，拒绝本地拼接伪 token。

**变更理由**：xvfb Linux Chrome 签发仍会在约 20 分钟后 `token_revoked`。对齐他人纯协议做法：用 Node 伪造浏览器环境执行官方脚本，而不是真 Chrome，也不是本地拼 `p`。

**安全决策**：token 不写日志；Node 没有独立出站 TLS。

**影响范围**：`internal/codexreg`、`scripts/sentinel_node.js`。依赖服务器 `node`。

### 2026-09-28 - 隔离签发 Sentinel，TLS 改 chrome_146_PSK

**变更内容**：协议 HTTP 全程改用 `chrome_146_PSK`。Chrome 只作为官方 Sentinel SDK 的 JS 环境：访问 chatgpt.com / auth.openai.com / Sentinel / Cloudflare 的网络被劫持到同一条 tls-client，避免第二套 TLS。OTP 在验证码页、建号在资料页签发，并同步协议会话 Cookie 供 SDK 读取。请求头补齐 Client Hints 全版本列表，并以 token 内 `id` 作为当次 `oai-device-id`。有头 Chrome 增加 Win32/WebGL 伪装。OTP 到 create_account 的间隔拉长。

**变更理由**：上一轮按页签发仍把完整 oauth 会话灌进 Linux Chrome，等于同一登录态上叠了 tls-client 和 Chromium 两套指纹，延迟复核后 AT 仍被 `token_revoked`。能活的全协议路径应保持单一 TLS 会话，Sentinel 只作为请求头。

**安全决策**：仍然禁止伪造 Sentinel；token 只记 JSON 键名和是否与 `oai-did` 匹配，不写 token 值。

**影响范围**：`internal/codexreg`。

### 2026-09-28 - 协议 Sentinel 按页签发，有头 Chrome，探针复用设备 ID

**变更内容**：官方 SDK 必须在对应 flow 的真实 auth.openai.com 页面上签发（OTP=验证码页，建号=资料页）。authorize / OTP / create_account / OAuth 回调 / session / 首次探针都改在同一有头 Chrome 里完成，不再把浏览器 token 贴到 tls-client 上提交。有 DISPLAY 时不再用无头 Chrome；HTTP UA/Client Hints 跟随本机 Chrome。导出探针复用注册 Cookie 里的 `oai-did` 和 UA。

**变更理由**：上一轮官方 SDK 已能同步建号，但约 17 分钟后 AT 仍被 `token_revoked`。对照能活的全协议实现，问题不在“有没有官方 SDK”，而在我们把 tls-client 和 Linux Chrome 两套指纹叠在一起，还在注册瞬间打 backend-api。全协议应是同一条 Chrome 146 TLS 客户端走完全程，Sentinel 只作为请求头。

**安全决策**：仍然禁止伪造 Sentinel；有头启动失败才回退无头，并写入 `auth_data.sentinel_display`。

**影响范围**：`internal/codexreg`、凭据探针、gptlive 延迟复检、README/设置页说明。

### 2026-09-28 - 导出复用 24 小时内已验证 AT，避免空耗代理

**变更内容**：出库不再每次都走住宅代理。满足「长期凭据 valid + AT valid + 上次真实探针未超过 24 小时 + JWT 未过期 + 未需重登」时直接导出。过期、从未探针、或上次明确失败时才刷新 Web Session/RT 并探针；刷新遇到 403/429 仍回退探测已有 AT。

**变更理由**：网页注册没有 RT，强制 `/api/auth/session` 既耗代理又容易被 CF 403 挡下刚验证过的号。

**影响范围**：`internal/chatgptauth`、账号导出文案、README/DESIGN。

### 2026-09-28 - 导出遇 Cloudflare 403 时回退探测已有 AT

**变更内容**：出库仍先刷新 Web Session / RT；若刷新只得到 403/429/网络类临时错误，且库里已有 access token，则对该 AT 再做一次真实 `conversation/init` 探针。探针通过即按 `already_valid` 导出，不因 session 接口被 CF 拦下而拒绝刚验证过的号。

**变更理由**：协议新号页面显示凭据/AT 均有效，导出却全部失败。线上该号 `refresh_last_error=http_403`，是 `/api/auth/session` 被挑战，不是 AT 已撤销。

**影响范围**：`internal/chatgptauth`、账号页导出错误提示。

### 2026-09-28 - GPT 只保留协议注册，禁止伪造 Sentinel

**变更内容**：GPT 生产路径不再提供浏览器引擎切换。HTTP 主流程保持 Chrome 146 TLS 客户端；`email-otp/validate` 与 `create_account` 改为同代理隔离 Chromium 调用官方 Sentinel SDK，并拒绝旧版 `gAAAAAB…~S` 本地拼接 token。单次注册超时扩到 8 分钟以覆盖 SDK 启动和收码。网页注册仍不伪造 refresh token。

**变更理由**：已提交的协议实现会本地构造伪 Sentinel，同步建号成功后异步反滥用复核会批量 `token_revoked`。用户要求全协议吞吐，但 Sentinel 必须是官方 SDK 现场签发。

**安全决策**：Sentinel token 不写日志；识别到旧伪 token 格式立即失败关闭，不降级、不重试伪造路径。

**影响范围**：`internal/codexreg`、`internal/producer`、设置页说明、README/DESIGN。

### 2026-09-25 - 注册后短时间 token_revoked 根因修复

**变更内容**：删除本地拼接的伪 Sentinel token，OTP/创建账号改为同代理隔离 Chromium 调用官方 Sentinel SDK；GPT 注册并发强制上限 2，实际执行 45 秒启动错峰；注册成功前保存完整 Web Session 并对 AT调用真实 backend-api 探针。网页注册不伪造 RT，也不把第二次非交互 Codex OAuth冒充注册成功条件。

**变更理由**：生产 63 条记录中 56 条 AT 在签发后数小时内被撤销，且旧逻辑所有账号均无 RT。账号使用不同住宅出口和不同身份/凭据指纹，排除了单一代理故障；共同异常是本地构造 `gAAAAAB...~S` 伪 Sentinel、并发 6 且配置的错峰从未执行。上游会同步建立账号并签发 AT，但随后异步反滥用复核撤销这些 AT，造成“刚注册可用、稍后 token_revoked”。

**安全决策**：Sentinel token、AT、RT、密码、Cookie都不写日志或列表响应；SDK token只存在于单次请求内。拿不到官方 Sentinel token时失败关闭，绝不回退伪造。AT被撤销只更新凭据状态，不删除邮箱、账号或注册记录。

**状态保持**：注册成功时完整 Web Session 和初始真实探针会把长期凭据/AT均记为有效。其后遇到 403、429、5xx或超时只记录最近临时错误并阻止当次导出，不覆盖此前已确认的长期凭据状态；只有明确登出、无长期凭据或永久认证失败才标记需重新登录。启动迁移会修复旧版本造成的“AT有效但长期凭据未知”记录。

**影响范围**：`internal/codexreg` 注册链、`internal/producer` 调度/并发、凭据测活与导出管线、设置页与运行文档。

### 2026-09-25 - ChatGPT AT 刷新、真实验证与安全出库

**变更内容**：新增 `internal/chatgptauth` 凭据管线与 Registration AT/长期凭据状态字段；测活与出库强制刷新、JWT 身份校验和 `conversation/init` 真实探针；批量部分失败时只输出验证通过项，并在 `X-Export-Stats` 返回分类统计。启动后对旧数据执行一次重新测活，不删除 AT 撤销的账号。

**变更理由**：旧 `livecheck.CheckChatGPT` 验证的是 Cookie Web Session，但 `handlers.Download`/`buildCPACredentials`/`buildCredentials` 仍直接输出注册时保存的 AT；OpenAI 可在 JWT `exp` 前撤销 AT，因而页面“alive”与 image2api 真实授权完全脱节。

**安全决策**：AT/RT/Cookie/密码仍只存在 `auth_data`/密码列与受鉴权的成功导出中；列表与日志接口统一清空或脱敏。新状态只保存 SHA-256 AT 指纹和非秘密 JWT 元数据。上游 body 不写日志或 API 错误，返回的错误只保留限长错误码。

**影响范围**：`internal/{chatgptauth,codexreg,handlers,models,db}`、GPT 账号页面、导出协议、数据库 AutoMigrate 和自动化测试。

### 2026-09-09 - ChatGPT 注册默认纯协议（不启动浏览器）

**变更内容**：新增 `codexreg/protocol.go`，用 bogdanfinn tls-client 以 Chrome 146 TLS/HTTP2 指纹直连完成 ChatGPT 注册全流程：`GET chatgpt.com/auth/login` 拿 CSRF Cookie → `POST /api/auth/signin/openai` → `GET auth.openai.com authorize`（服务端自动发出邮箱 OTP）→ `POST /api/accounts/email-otp/validate` → 新号走 `POST /api/accounts/create_account`（name + birthdate，按注册年龄换算）→ 跟随 callback 302 建立网页会话 → `GET /api/auth/session` 取 access token → 从 Cookie Jar 导出 ChatGPT/OpenAI 域完整 Cookie，产出与浏览器引擎完全一致的 `auth_data`（含 `register_engine=protocol`）。新增设置项 `chatgpt_engine`（默认 `protocol`，可切 `browser` 回退旧路径），设置页有对应下拉框；浏览器进程池仅在浏览器引擎下启动。错误映射：命中 Cloudflare challenge（`cf-mitigated`）、authorize 返回 `rate_limit_exceeded` → `ErrIPBlocked` 让上层换 IP；已注册/已停用 → `ErrAccountTaken`；年龄/Terms 拒绝 → `ErrTermsRejected`；OTP 被拒自动重发重试一次。线上实测：`TeenaTu24911@outlook.de` 纯协议建号 18 秒，35 个 Cookie、access token 齐全，livecheck 返回 `alive`。

**变更理由**：最初只观察到同步接口可在无 Sentinel 情况下返回成功；后续长时间验证证明同步成功不代表通过异步反滥用复核。2026-09-25 起关键账户动作必须由官方 Sentinel SDK签发当前 flow token，无法签发时失败关闭，不再以伪造或缺失 Sentinel 的同步成功作为可用凭据依据。

**决策依据**：协议引擎产出与浏览器引擎同构（同 UA 族、同 Cookie 域、同会话类型），测活/导出/CPA 下游零改动。Sentinel 是最大不确定项：脚本数周一换版，一旦服务端开始强制校验，协议请求会在 authorize/validate 被拒并映射为可重试错误，此时切换 `chatgpt_engine=browser` 即回到真实 Chrome 路径，两条引擎共用同一套 `Input`/`Result` 与错误语义。指纹与行为对齐真人的价值体现在 Sentinel/前端遥测被强制时；当前阶段先用协议引擎换取吞吐，把浏览器引擎作为随时可切换的回退。

### 2026-09-06 - ChatGPT 网页会话持久化、消除 token-only 401 误判

**变更内容**：注册成功后保存 ChatGPT/OpenAI 域完整 Cookie；开启预热时真实网页对话失败即注册失败；测活改为恢复 Cookie 后验证 `/api/auth/session`，旧 token-only 记录标 unknown；下载接口和管理页新增“网页会话”格式，单账号 JSON、多账号 ZIP。

**变更理由**：线上记录只保存 `/api/auth/session` 派生的 access token，随后销毁 BrowserContext；测活又在全新无 Cookie 的浏览器中用 Bearer 请求 `/backend-api/me`。该请求返回 401 只能说明凭据组合不被端点接受，不能证明原网页登录态失效，也无法满足网页生图所需的会话语义。

**影响范围**：`internal/codexreg` 会话采集与成功条件、`internal/livecheck` 与 `handlers/livecheck.go`、`handlers/produce.go`、GPT 账号管理页和文档。旧数据无 Cookie，不能无损补回，只能保持 unknown 或重新登录/注册。

**决策依据**：验证目标是 ChatGPT 网页会话，因此持久化和测活都以 Cookie 会话为边界；access token 导出仅保留兼容，不再作为网页会话存活判据。

### 2026-09-03 - ChatGPT 注册指纹与行为对齐真人、测活去关联

**背景**：注册出来的号在生第一张图前后大量被停用，且常常整批一起死，说明问题主要在"账号被关联"和"注册即被打上自动化标记"，而不是单个号的使用量。对比新旧浏览器指纹后确认旧注册浏览器有多处硬伤：`Network.setUserAgentOverride` 写死 Chrome/150 却没带 `userAgentMetadata`，导致 Client Hints 整体消失（`Sec-CH-UA` 不发、`navigator.userAgentData.brands` 为空）；`AcceptLanguage` 传了带 q 值的字符串，发出去的请求头是畸形的 `en-US,en;q=0.9;q=0.9`；rod 默认套 "Mac Chrome/114 1280x800" 设备模拟，`devicePixelRatio` 变成 1.0000000149；stealth 把 WebGL 伪造成 Mac 的 "Intel Iris OpenGL Engine"、`hardwareConcurrency` 写死 4，与 Win32 UA 互相矛盾；实际运行的是 Chrome 128 旧 headless；所有点击是 `element.click()`（`isTrusted=false`），所有输入是一次性 `insertText`（零按键事件）。测活则用服务器同一 IP、同一个浏览器并发探测所有账号的 token，直接把整批号关联在一起。

**变更内容**：
- 新增 `codexreg/launch.go`：`LaunchBrowser` / `Session.NewPage`。new headless；删掉 rod 的 Puppeteer 风格默认参数、随机非零调试端口、`NoDefaultDevice`；优先本机安装的 Chrome/Edge（设置 `chatgpt_browser_bin`，`rod` 强制内置 Chromium）；有认证的 http 代理走本地认证桥；UA 取浏览器真实 UA 只去掉 Headless 标记，Client Hints 从一个回环安全上下文页读出真实值、仅把 `HeadlessChrome` 品牌换回 `Google Chrome`/丢弃（Chromium）后原样回写；语言列表不带 q 值；每次随机一套常见分辨率并用 `setDeviceMetricsOverride` 还原"屏幕 > 窗口 > 视口"层次。
- 新增 `codexreg/human.go`：`HumanClick`（光标缓动轨迹 + 按下/抬起，`isTrusted=true`）、`HumanType`（逐键 keydown/keyup，Shift 字符带修饰键，随机间隔）；`browser.go` 全部改用它们并加入步骤间随机停顿，去掉 stealth。
- 新增 `codexreg/warmup.go`：注册成功后在同一浏览器发一条普通问题并等回复（设置 `chatgpt_warmup`，默认开），失败只记日志不影响结果。
- `Result`/`auth_data` 新增 `user_agent`、`screen`、`registered_ip`、`registered_country`、`registered_timezone`、`registered_at`、`warmed_up`、`proxy`，供下游沿用同 UA / 同地区用号；导出格式（Sub2API / CPA）不变。
- `livecheck.CheckChatGPT` 改为每个账号独立起一个与注册同指纹的浏览器、独立代理出口（优先沿用 `auth_data.proxy` 的线路，BestGo 每号换 session），逐个探测并错开间隔；`handlers` 按账号数放大超时。删除 `livecheck/browser.go`。
- 姓名池从 15×15 扩到 60×60；设置页新增「GPT 注册后预热对话」「GPT 注册浏览器」。

**影响范围**：`internal/codexreg`、`internal/livecheck`、`internal/handlers/livecheck.go`、`internal/producer/producer.go`、`static/settings.html`、文档。单号注册耗时增加约 30~90 秒（真人节奏 + 预热）；全量测活改为串行、每号约 6~10 秒。Grok / Adobe / Leonardo 等其它平台不受影响。仍无法在本项目内解决的风险：`+别名` 裂变子号与母号的天然关联，以及下游网关用固定服务器 IP、无浏览器指纹批量调用 backend-api 的使用方式。

### 2026-09-03 - ChatGPT 共享浏览器进程池、IP 拦截识别、线上实测

**背景**：用户要求"全协议 + 存活率"。评估结论：ChatGPT 注册链路每步都要 OpenAI Sentinel（VM 混淆 JS 指纹载荷 + PoW + Turnstile/Arkose），脚本几周换版，外层 Cloudflare 还校验 TLS/HTTP2 ↔ UA ↔ Client Hints ↔ Sentinel 自洽性；纯协议既是常态化跟版，其产出账号的画像（tls-client 指纹 + 零前端遥测）又正是批量封号的画像，与"存活率"目标相悖（Grok 能纯协议是因为 x.ai 只有一层 Turnstile）。用户真实诉求是资源与速度，改为在真实 Chrome 路线上做"共享进程池"。

同时巡检线上库（457 已注册 / 176 失败）：9-02 晚并发 7、`proxy_enabled=0` 直连机房 IP（Arosscloud AS400619，`hosting=true`）时 168 个失败全是 `context deadline exceeded`，截图两类：Cloudflare「Verify you are human」整页拦截、提交邮箱后按钮永远转圈——都是出口 IP 被拦，旧代码却按"邮箱失败"白等 60 秒再进 30 分钟冷却。

**变更内容**：
- `codexreg/launch.go` 拆出 `host`（Chrome 进程：真实 UA / Client Hints，进程级属性）；新增 `codexreg/pool.go`：`Pool.Acquire` 用 `Target.createBrowserContext{proxyServer}` 为每个账号建独立上下文（cookie / 缓存 / 代理出口 / 窗口尺寸 `Browser.setWindowBounds` / 屏幕 / 语言 / 时区互不共享），`ContextsPerHost` 控制每进程账号数，进程按 `HostMaxAge` / `HostMaxContexts` 退役、最后一个上下文释放后关闭。有认证的 http 代理在池模式下同样走本地认证桥（进程级 `HandleAuth` 会串号，不支持带账号密码的 socks5）。`Session.Close` 区分独占进程 / 归还上下文。本地 `fptest -mode pool` 验证：同进程两个上下文屏幕不同、cookie 不串、第二个上下文分配 2ms。加 `--force-webrtc-ip-handling-policy=default_public_interface_only` 防 STUN 泄露真实 IP。
- `codexreg/browser.go`：`Race()+MustDo()` 状态机改为不 panic 的轮询（`pollState` / `pollStateJS`），加 `waitEmailForm`；识别 Cloudflare 整页 / 可见 Turnstile 与"提交后按钮持续处理态无响应"为新错误 `ErrIPBlocked`；按钮未进入处理态则先重提交一次再判定。页面句柄改为 `base`（只绑任务 ctx）+ 每步派生 `Timeout`，不再链式 `CancelTimeout()`——它会 cancel 掉上一步的 ctx，`HumanType` 等保留旧句柄的调用就会 `context canceled`。提交按钮定位改为与语言无关的 `submitButtonJS`（表单内 submit → 唯一主按钮 → 回车），日文界面下不再"未找到提交按钮"。`human.go` 不再用 rod 的 `ScrollIntoView/Focus/SelectAllText`（内含 `WaitStableRAF`，遇到持续动画会等到超时，实测资料页填两个框耗尽 60 秒），改为直接 DOM 调用。
- `codexreg/warmup.go`：实测新账号第一次发消息会弹「準備が完了しました / You're all set」条款确认层，可能在进入主界面时、也可能在第一次敲键时出现并吞掉发送；改为发送前后都检测（`gateButton`：屏幕中央顶层大按钮，排除顶部 Chat/Work 分段控件）并点掉、被吞则重发；输入框识别用 `findPromptBox`（多套候选选择器 + `elementFromPoint` 确认顶层可点到）；回复判定同时看 assistant 节点 / 停止按钮 / URL 进入 `/c/` / 用户消息。预热失败保存截图。
- `producer`：按 `chatgpt_browser_pool`（默认开）/ `chatgpt_contexts_per_host`（默认 4）建池、任务结束关池；`ErrIPBlocked` 与 `ErrTermsRejected` 一样换住宅 IP 重试（最多 3 次），耗尽后标 `register_failed` 并提示开代理。GeoIP 查询超时 30s → 12s。`livecheck` 批量时也用池（每号一个上下文）。设置页新增两项。
- 姓名池等前一条目内容不变。

**验证**：服务器（16C/16G，Chrome 151，BestGo JP 住宅代理）连续 6 次单号端到端注册成功，耗时 82~185 秒（含 20~75 秒预热）；池模式并发 2 号同一进程、各自出口 IP 不同，1m43s / 1m58s 双成功、`warmed=true`，进程用完即关（`hosts=1 active=0`）。第一次 e2e 直连模式复现线上"提交无响应"，现已识别为 `ErrIPBlocked`。

**影响范围**：`internal/codexreg/{launch,pool,browser,human,warmup}.go`、`internal/producer/producer.go`、`internal/livecheck/chatgpt.go`、`internal/handlers/livecheck.go`、`static/settings.html`、文档。线上建议：开启 `proxy_enabled`（直连机房 IP 会被 Cloudflare 拦）、并发 6~8、每进程 4 个上下文；`fission_count` 视存活率需要调低。

### 2026-08-10 - Adobe 注册不再使用裂变账号

**变更内容**：`adobeproducer.StartFromAccounts` 从 ChatGPT 账号池取号时加 `is_mother = 1` 过滤，只用母号；裂变号是 `+别名` 邮箱，Adobe 把它视作同一邮箱，用来注册会撞号。不足部分仍从已验证邮箱池补齐，逻辑不变。

### 2026-08-10 - Adobe 注册提速与并发/代理配置归一

**变更内容**：Adobe 建号后先用浏览器 Cookie 直接探一次 cookie→token，命中身份核验就直奔核验页（核验取码与页面加载并行），不再先打开 Firefly 白等就绪超时；探测失败才回退原来的 `passAdobeRide` 路径，Firefly 就绪等待从 25 秒收到 15 秒，各处页面轮询从 700ms~1s 收到 250~300ms，收码轮询 5 秒收到 3 秒。配置上删掉 `adobe_max_concurrency` / `grok_max_concurrency`，两个生产器只读全局 `max_concurrency`；Adobe 代理不再读 `adobe_proxy_enabled` / `adobe_proxy_list`，统一跟全局 `proxy_enabled` / `proxy_list`。无头仍按平台分开（`adobe_headless` / `grok_headless`）；Adobe 无头照搬 grokreg 的方案——显式 `--headless=new` 并把 UA 里的 HeadlessChrome 标记改回普通 Chrome（否则注册页停在加载动画进不了表单）。后续再收紧：收码轮询 3 秒收到 2 秒，模拟人手输入间隔 40~110ms 收到 25~70ms；验证码提交失败重试前先点「重新发送」，否则重试会一直等一封不会再来的新邮件直到收码超时。实测无头并发 2 单号约 52~58 秒；并发提到 4 时单号退化到 71~78 秒且一半卡在验证码重试，故全局并发保持 2。同 IP 连注约 30 个号后 Adobe 会弹 hCaptcha 图形验证（提交步永远推进不了）：`submitAndAdvance` 超时前检测 `iframe[src*="hcaptcha.com"]`，命中直接报 `errCaptchaPuzzle` 快速失败并提示开代理，第一步也不再做无意义的整页重试；规避方式是开启全局代理（BestGo 动态住宅代理按任务轮换出口 IP）。

**动机**：线上日志显示单号约 83 秒里有 32 秒是「先开 Firefly、等就绪超时、才发现被核验拦住」的纯白等；同时按平台各一把并发/代理键容易和设置页上的全局值不一致，出现 Adobe 排队逐个跑的情况。

### 2026-08-08 - Turnstile 签发脚本纳入仓库

**变更内容**：把 `turnstile_mint.py` / `turnstile_pool.py` 收进 `scripts/`（附 `scripts/requirements.txt` 记录 venv 依赖版本），`turnstileScriptPath` 只在我们自己的位置查找，顺序为「可执行文件同目录 scripts → `<prefix>/share/chatgpt-register/scripts` → 当前目录 scripts → `/usr/local/share/chatgpt-register/scripts`」，都找不到直接报错并列出查找过的目录，不再回落到其他项目装在 `/usr/local/share/grok-reg` 的副本；venv 缺失时 python 回落到系统 `python3`；日志新增一行打印实际使用的脚本与解释器。

**变更理由**：这两个脚本原本是另一个项目（/opt/Grok-Register）的 install.sh 装到 `/usr/local/share/grok-reg/` 的，同机的 grok-web.service 也在用同一份——仓库里没有，本地开发跑不了签令牌，对方卸载/升级还会连带把我们的注册搞挂。

**影响范围**：`internal/grokreg/turnstile_mint.go`、`scripts/`。部署需把 `scripts/*.py` 装到 `/usr/local/share/chatgpt-register/scripts/`（服务器已装）；实测服务二进制解析到部署副本、仓库内跑解析到 `scripts/` 副本，直连注册一个号 31 秒、Console 额度正常。CloakBrowser 的 venv（`/opt/cloakbrowser-venv`）仍是外部依赖，按 requirements.txt 可重建。

### 2026-08-08 - Grok 代理跟随全局开关

**变更内容**：删除 `grok_proxy_enabled` / `grok_proxy_list` 这两个隐藏键的读取逻辑，Grok 注册直接跟设置页上的 `proxy_enabled` + `proxy_list`。

**变更理由**：设置页只有全局开关，Grok 私有开关在库里为 1 时，页面显示"未启用代理"但实际在走代理，看不出来也没法关。

**影响范围**：`internal/grokproducer/producer.go`。服务器上这两个键已删。

### 2026-08-08 - Grok 注册配置缓存

**变更内容**：`sitekey / Next-Action id / router state tree` 在进程内缓存 20 分钟（`signupConfigTTL`），命中缓存时只做一次 `WarmSignup` 养 cookie + 探 Cloudflare，跳过抓 `_next` JS chunk 找 action id；注册成功后写入缓存，注册未拿到 SSO 或缓存 warm 不过则丢控重抓。Turnstile 令牌签发也提前到取码之前启动，与取码、等码全程重叠。

**变更理由**：这三个值只跟着 x.ai 发版变，每个号重抓要多花 3～22 秒。

**影响范围**：`internal/grokreg/protocol_register.go`。实测同进程连续注册：首号 37 秒（抓配置 10 秒），次号 26 秒（复用配置 1 秒）。此时耗时几乎全在 Turnstile 签发（经住宅代理约 23 秒，直连 13 秒），且已完全与收码重叠。

### 2026-08-08 - Grok 协议注册提速

**变更内容**：Turnstile 令牌改为在等验证码期间并行签发（令牌有效期约 5 分钟，与收码重叠后基本不占关键路径）；删除注册后的 `CreateSession` 换新 SSO 步骤（`createFreshSessionSSOProto`），直接用 Server Action 返回的注册 SSO。

**变更理由**：换新 SSO 那步原本是为 CPA 设备授权准备的（设备授权对全新 SSO 更挑），CPA 已移除后不再需要；它自身还要再签一次 Turnstile，实测占用约 28 秒。实跑验证：注册 SSO 直接过 Console DPoP + `/v1/usage`，额度 chat 10/10 · image 5/5 · video 2/2。

**影响范围**：`internal/grokreg/protocol_register.go`。单号实测 77 秒（旧 browser 引擎）→ 47 秒；并发 2 时 2 个号 56 秒完成（约 28 秒/号），瓶颈是 CloakBrowser 签发令牌的 CPU 占用。

### 2026-08-08 - Grok 无头注册可用

**变更内容**：`grok_headless=1` 时改用 new headless（`--headless=new`），Turnstile 补丁扩展在无头下同样加载（`window.__cfSolve` 是注入签发 token 的必要条件），并把无头 UA 里的 `HeadlessChrome` 标记改回普通 Chrome（`Emulation.setUserAgentOverride`）。

**变更理由**：旧 `--headless` 在 Chrome 128 下忽略扩展，无头会拿不到 `__cfSolve`，且 UA 暴露 HeadlessChrome 会被 Cloudflare 直接拦。

**影响范围**：`internal/grokreg/browser.go`。默认引擎 `protocol` 本身就不开可见浏览器（浏览器只用于签 Turnstile，且 CloakBrowser 走 offscreen），实测一个号约 57 秒；`grok_engine=browser` 的旧全程浏览器流程约 77 秒。

### 2026-08-08 - Grok 导出去掉 CPA，只留 Console 与 Sub2API

**变更内容**：Grok 下载接口的 `format` 只接受 `console`（默认）与 `sub2api`，删除 CPA(xAI OAuth) 导出分支与打包逻辑；页面按钮改为「导出 Console」/「导出 Sub2API」，行内按钮为 Console 与 Sub。

**变更理由**：CPA 号池不再使用，Grok 只出 Console 号和 Sub2API 的 sso 池。

注册流程里为 CPA 加的那步（OAuth 设备码流程铸造 `cpa_xai`）也一并移除：删掉 `internal/grokreg/cpa_mint.go` 和 `internal/grokreg/oauth/`，协议注册与浏览器注册都不再跑设备授权，注册少一次外部往返和一处失败点。新号 `AuthData` 不再有 `cpa_xai`，测活只走 Console 探测（老号仍可用 refresh_token 回退）。

**影响范围**：`internal/handlers/grok.go`（删除 `grokCPAAuth`/`downloadGrokCPA`，恢复 `downloadGrokSub2API`）、`internal/grokreg/browser.go`、`internal/grokreg/protocol_register.go`、删除 `internal/grokreg/cpa_mint.go` 与 `internal/grokreg/oauth/oauth.go`、`static/grok.html`、`static/grok.js`。

### 2026-08-08 - Grok 测活改为 Console 额度探测

**变更内容**：Grok 测活优先用账号 sso token 走 console.x.ai 的 DPoP 流程（`POST /v1/dpop/token` 换一次性 token，再带 DPoP proof 读 `GET /v1/usage`），把 chat/image/video 额度写入新字段 `console_quota` 并在列表「存活」列展示；没有 sso 的旧账号仍回退到 xAI OAuth refresh_token 授权探测。401 或非 Cloudflare 的 403 判死，Cloudflare / 429 / 5xx / 超时保持 unknown。

**变更理由**：导出目标已经是 Console 号，测活也应该验证 Console 这条链路，并顺带给出账号真实可用额度，而不是只验证 OAuth 凭据。

**影响范围**：新增 `internal/livecheck/grokconsole.go`；`internal/livecheck/grok.go`（`GrokItem.SSO` + `GrokResult`）、`internal/handlers/livecheck.go`、`internal/models/grok.go`（新增 `console_quota` 列，AutoMigrate 自动补）、`static/grok.js`、`static/style.css`；ChatGPT/Adobe 测活不变。

### 2026-08-08 - Grok 导出改用 grok2api Console 格式

**变更内容**：Grok 页面的 sso 导出由旧的 `{"ssoBasic":[…]}` 池改为 grok2api 的 Grok Console 账号导入 JSON（`{"provider":"console","accounts":[{"name","email","sso_token"}]}`），`format` 取值改为 `console`；旧值 `sub2api` 与缺省仍按 `console` 处理。

**变更理由**：grok2api 现在按 Provider 导入账号，Console 号池只认 `provider=console` + `sso_token` 的文档格式，旧 `ssoBasic` 池无法直接导入。

**影响范围**：`internal/handlers/grok.go` 的 Grok 下载接口与文件名，`static/grok.html`、`static/grok.js` 的导出入口文案；不改动 CPA 导出和 ChatGPT/Adobe 导出。

### 2026-07-28 - 新增独立 Adobe（Firefly）注册

**变更内容**：新增与 ChatGPT/Grok 隔离的 Adobe 注册子系统：`models.AdobeRegistration` + `adobe_registrations` 表、`internal/adobereg` 浏览器流程、`internal/adobeproducer` 生产器（复用邮箱池自动取码）、`handlers/adobe.go`、`/api/adobe/*` 路由、`static/adobe.html`+`adobe.js` 页面与侧边栏入口；Cookie 导出支持字符串 / JSON 对象 / 批量数组三种格式。

**变更理由**：用户需要在同一管理台注册可用 Firefly 免费生图/生视频的 Adobe 账号，且不能与现有平台的表、路由、页面状态混用。

**影响范围**：新增独立包与页面；`main.go`（启动回收 + 路由 + 静态页）、`internal/db/db.go`（AutoMigrate + 孤儿回收）、`internal/handlers/registration.go`（Handler 注入 `AdobeProducer`）、`static/layout.js`（侧边栏）少量接线；不改动 ChatGPT/Grok 既有行为。

### 2026-07-28 - 裂变邮箱改用 plus addressing

**变更内容**：裂变子号由 `email-001@…` 改为 `email+001@…`，母号解析和邮箱注册数量统计同步按 `+` 别名识别。

**变更理由**：`-` 是邮箱本地部分的普通字符，不会投递到母号；支持 plus addressing 的邮箱服务会将 `+tag` 地址投递到母号。

**影响范围**：裂变邮箱生成、母号归属恢复、邮箱注册数量统计、单元测试及使用文档。

### 2026-07-25 - 增加 CPA 凭据导出

**变更内容**：GPT 注册增加 Sub2API 与 CPA 两个直接导出选项；后端生成 CPA 扁平认证 JSON，批量时按账号打包 ZIP，并从 JWT 提取准确过期时间。

**变更理由**：让已注册账号无需手工转换即可放入 CLIProxyAPI 的 `auth-dir`，同时保持原有 Sub2API 导出接口兼容。

**影响范围**：账户下载接口、CPA 文件打包与命名、GPT 注册交互、单元测试及使用文档。

**决策依据**：对照 CLIProxyAPI 当前 `CodexTokenStorage` 与文件加载器字段定义；空缺的 OAuth refresh/id token 保持为空，不伪造不可用凭据。

### 2026-07-25 - 重新认证范围选择

**变更内容**：邮箱管理页的“重新认证”提供“仅认证失败邮箱”和“认证全部邮箱”两个明确选项；存在勾选项时只显示并执行“认证所选邮箱”。后端为失败状态提供独立入队方法，并拒绝混合或空范围请求。

**变更理由**：避免重试单个失败邮箱时误将所有已认证邮箱重新入队，同时保留显式的全量认证入口。

**影响范围**：邮箱管理交互、重新认证接口请求体、后台邮箱认证服务及测试。

### 2026-07-25 - Outlook Graph / IMAP 双协议兼容

**变更内容**：令牌刷新支持 `AADSTS90023` 自动回退，按 OAuth scope 选择 Graph 或 IMAP；新增 IMAP XOAUTH2 真实认证、收件箱/垃圾箱列表、UID 正文读取与 MIME 解析。

**变更理由**：现有 91 个邮箱的刷新令牌只授权 `IMAP.AccessAsUser.All` 等 Outlook 协议权限，不能访问 Graph；仅使用 Graph `.default` 会把全部有效凭据误判为失败。

**影响范围**：`internal/mailfetch` 协议选择、邮箱认证、网页取件、注册验证码读取、Go 依赖与项目文档。

**决策依据**：保留 Graph 路径兼容现有令牌，同时以固定 Outlook TLS 端点承载旧式 IMAP OAuth 令牌；两条路径都验证真实邮箱访问能力。

### 2026-07-25 - 后台邮箱认证与列表批量删除

**变更内容**：把邮箱认证从浏览器并发任务迁移到持久化服务端 worker；增加重新认证、邮箱全部删除、账户全部删除，并在所有账户列表页面提供入口。

**变更理由**：页面刷新会导致原批量任务永久中断；逐条删除大量记录效率低且容易遗漏。

**影响范围**：邮箱导入与状态流转、Microsoft OAuth 重试、Gin 路由、邮箱管理、GPT 注册、仪表盘、项目与模块文档。

### 2026-09-26 - 新增 Muse (muse.ai) 注册渠道

**变更内容**：移植 muse-kit（Python）为 `internal/musereg`（Shifter 网页代理守门、比特浏览器指纹 profile / rod 回退、iframe 隔离世界填表）、`internal/museproducer`（无代理池、按收件人精确匹配取码、落地判定映射 registered/waitlist/register_failed）、`internal/models` MuseRegistration 表、`/api/muse/*` 路由与「Muse 注册」页面；`mailfetch.Message` 增加 To 字段用于并发取码防串线；设置键 `muse_mail_domain / muse_country / muse_bitbrowser_api / muse_headless / muse_max_concurrency`。

**变更理由**：Muse 无密码账号、按落地页判定结果，且出口由 Shifter 代理决定，故不走项目代理池、也不做测活。

**影响范围**：`internal/musereg`、`internal/museproducer`、`internal/handlers`、`internal/db`、`internal/mailfetch`、Gin 路由、static 页面与导航、README。

### 2026-12-16 - Muse：拒绝态归因、出口 IP 查重、直连模式（修复「你目前无法创建新账户」）

**变更内容**：
- `internal/musereg/refusal.go`：新增拒绝文案规则表（中/英，signup_refused / signup_limited / email_rejected / code_wrong / proxy_down）与 `RefusalError`；守门、等待表单、提交后、落地各阶段命中即早停并归因，不再把「无法创建新账户」报成"profile-form 超时未出现"；`classifyLanding` 增加 `refused`。
- `internal/musereg/exitip.go` + `models.MuseExitIP` + `muse_exit_ips` 表：出口 IP 查重（一个出口只建一个号）。Shifter 模式撞 IP 点「结束会话」重开（≤3 次），直连模式返回 `ErrIPReused` 由 producer 换代理重试（≤3 次）。
- 直连模式 `Input.Direct` + `Input.Proxy`：不经 Shifter，用「渠道代理 → Muse」的住宅代理直连 muse.ai；比特 profile 写入代理（proxyType/host/port/账号密码），rod 回退路径支持 `--proxy-server` + 本地认证桥。未配代理时自动回退 Shifter，避免暴露本机 IP。
- `proxypool` 新增 `muse` 渠道（label「Muse」，预算 8 分钟）；`museproducer` 直连时取渠道代理、撞 IP 换代理重试、连续 2 个硬拒自动停批；`prodcore.ClassifyFailure` 增加「被风控拒绝(换IP/换域名/冷却)」。
- 修复 `monthNames` 漏 `December`；修复设置页 Muse 四个设置项只渲染不加载/不保存的问题，并新增 `muse_direct` 开关。
- 旧 diaglive 诊断测试加 `MUSE_DIAG_PORT` 跳过守卫（原先默认连 50280 端口导致 `go test ./internal/musereg` 必红）。

**变更理由**：线上实测（muse-kit 探针）表明：走 Shifter 时页面与后续请求都由 Shifter 通道转发，Meta 看到的是 Shifter 的共享出口 IP，浏览器里配住宅代理无效；且原实现没有任何拒绝态识别，撞「你目前无法创建新账户」后只会等到超时，归因为「守门失败 / profile-form 超时」，既看不出原因也不会停批。另外 `randIdentity` 的月份表漏了 December。

**影响范围**：`internal/musereg`、`internal/museproducer`、`internal/models`、`internal/db`、`internal/proxypool`、`internal/prodcore`、`static/settings.html`、README。

### 2026-12-16 - Muse：出口 IP 必须在主世界测（隔离世界会测到本机 IP）

**问题**：`measureExitIP` 原先在该 frame 的隔离世界（`PageCreateIsolatedWorld`）里 `fetch('https://ipinfo.io/json')`，实测返回**本机出口**（如 `20.89.104.60` 东京 Azure）；而同样的 fetch 在**主世界**返回 Shifter 的香港出口（`42.200.83.15` HKT / `218.255.250.186` HKBN）。原因是 Shifter 在主世界里改写了 `fetch`（隔离世界看到的是浏览器原生 fetch，`window.fetch` 的 toString 仍是 native）。这会让 Shifter 模式下所有账号都测到同一个本机 IP，被 `muse_exit_ips` 查重误判成「出口 IP 已被使用过」。

**修复**：`frames.go` 新增 `evalMain`（`Runtime.evaluate` + 该 frame 的默认执行上下文）与 `contextWatcher`（导航前用 `EachEvent(RuntimeExecutionContextCreated)` 收集 frameId→contextId；Rod 的 EachEvent 先 enable 再订阅，所以必须在导航前开始订阅）。`measureExitIP` 改走 `evalMain`。直连模式下浏览器级代理对两个世界都生效，主世界同样正确。

**验证**：新增 `TestLiveDryRun`（`MUSE_DIAG=1 go test ./internal/musereg -run TestLiveDryRun -v`）：真实经 Shifter 打开 muse、过 Cap 验证、填好邮箱、Continue 可用后停在提交前（`Input.DryRun`，不发任何注册请求）。实测通过，出口 `42.200.83.15 / Tung Chung / HKT Limited`。

### 2026-12-16 - Muse：排除台湾区；识别等候名单；记录年龄验证

**变更内容**：
- `internal/museproducer`：`museBlockedCountries`（`tw` → 「台湾区已排除（Muse 账号不可用/等候名单）」），`run()` 命中国家即写 `【地区已排除】` 并退出，不建浏览器/不烧邮箱；`defaultCountry` 由 `hk` 改为 `us`。
- `internal/musereg/flow.go`：`classifyLanding` 的 waitlist 补充线上中文文案「你已加入等候名单 / 尚未在你的国家或地区开放」。
- `static/settings.html`：`muse_country` 提示改为默认 `us` 并注明台湾已排除。
- 数据：`muse_country` 改为 `us`；已产出的 3 个台湾账号（#19/#28/#30）标记为 `register_failed` + `【地区已排除】台湾区账号不可用…`（保留数据，可逆）。

**变更理由**：用户实测台湾区账号打开 Muse 只进「你已加入等候名单 / Muse 尚未在你的国家或地区开放」，不能用；公开资料确认 Muse 18+ 需年龄验证（`muse.ai/access/verification`：视频自拍 / 证件 / 信用卡 $1 预授权 / 关联 IG 或 FB），`access/disclosure` 只是注册流程终点、不等于账号可完整使用。US/KR 的号全部停在该 challenge。

**影响范围**：`internal/museproducer`、`internal/musereg`、`static/settings.html`、README。

### 2026-12-16 - Muse：等候名单不加入、换 Shifter 出口重试；台湾区恢复可注册

**变更内容**：
- `internal/musereg/flow.go` 新增 `retryWaitlist` / `rotateShifterSessionTo` / `landingAfterRotate` / `reloginAndClassify` / `clickContinueWithMeta` / `waitlistCountryPlan`：落地 `waitlist` 时不点「Join waitlist」，结束 Shifter 会话换出口后重开 `/access` 再判；同国换 2 次仍等候就换别的国家出口（jp/tw/uk/us/sg/kr/hk）；换出口后若回登录页用同邮箱重新收码登录（含「Continue with your Meta Account」选择页点 Continue）。`run()` 落地等待循环也会先处理该选择页。
- `internal/musereg/flow.go` 新增 `shifterEgressRisk`（并接入 `ensureExitIP`）：Shifter 出口命中机房/云（Cloudflare/Datacamp/AWS 等）或移动运营商（NTT DOCOMO 移动/T-Mobile 等）时，在提交邮箱前结束会话换出口（≤2 次）。Google Fiber 属住宅宽带，不算机房。
- `internal/museproducer`：`museBlockedCountries` 清空（台湾区恢复可注册）；`defaultCountry` 改为 `jp`（日本出口实测免年龄验证）；`WaitCode` 取到码后把 `since` 推到该码邮件之后（`codeMailTime`），支持同一次注册内多次收码（换出口后重登）；`waitlist` 落地日志不再写「注册成功」。
- 数据：此前被标记排除的 3 个台湾账号（#19/#28/#30）保持 `register_failed`，如需可另行恢复。
- `static/settings.html`：`muse_country` 提示改为默认 `us` → 实际默认 `jp`（Muse 已开放地区；台湾恢复可用；美国/韩国会触发年龄验证）。

**变更理由**：用户实测：落地等候名单时不要点「Join waitlist」；应换 Shifter 出口重试、仍等候继续换，必要时换别的国家 IP；台湾因此可以继续注册。日本出口（Shifter JP，固网 ISP）实测注册后直接到 `access/disclosure`，不触发 `Confirm your age`。

**影响范围**：`internal/musereg`、`internal/museproducer`、`static/settings.html`、README。

### 2026-12-16 - Muse：`Get started with Muse` 页自动点 Continue 进入 onboarding

**变更内容**：`internal/musereg/flow.go` 新增 `advanceDisclosure`：落地 `ready`（`access/disclosure`「Get started with Muse」）后自动点 Continue，并记录后续 onboarding 页面（起名/连接服务等）；遇到可点的 Continue/Get started/Next 继续点，需要填输入（按钮 disabled）就停下，绝不点授权/连接类按钮。`Continue with your Meta Account` 选择页的 Continue 由 `clickContinueWithMeta` 负责（已在落地等待与换出口重试里调用）。

**变更理由**：用户实测：已有 Meta 账号的邮箱重登时会先出「Continue with your Meta Account」选择页，点 Continue 后才到「Get started with Muse」页，再点 Continue 才进 Muse；这些 Continue 步骤要纳入自动流程。

**影响范围**：`internal/musereg`、README。

### 2026-12-16 - Muse：采集浏览器会话并支持 Cookie 导出（号池用）

**变更内容**：
- `internal/musereg/flow.go` 新增 `captureSession`（落地并点完 Continue 后调用）：CDP `Network.getAllCookies` 取全量 Cookie（含 httpOnly、domain/path/expires/sameSite）+ 拼 `cookie_header`，顶层页取 UA / 时区 / 屏幕 / 语言 / DPR，连同 `mode`（shifter/direct）、出口 IP/城市/运营商、`captured_at` 存进 `Result.Session`。
- `internal/models/muse.go` 新增 `session` 列；`internal/museproducer` 落库；`internal/handlers/muse.go` 新增导出格式 `web`（`*.session.json`；多账号 zip），对象含账号字段 + cookies/cookie_header/user_agent/指纹/出口/mode。
- `static/muse.js` / `static/muse.html` 增加「Cookie」行内按钮、「导出未出库→账号 Cookie」、批量「导出 Cookie」。
- `internal/musereg/exitip.go`：`riskyOrgKeywords` 增补 NTT DOCOMO 移动（AS9605）/ DOCOMO Inc；`RiskyEgress` 对 Google Fiber 例外（住宅宽带）。

**变更理由**：号池需要 Cookie 恢复登录态。注意：Shifter 模式下 muse 页面在 `web.p.shifter.io` iframe 里，Cookie 属 Shifter 域（mode=shifter），不能直接复用；直连模式（住宅代理直连 muse.ai）Cookie 属 muse.ai/Meta 真域才可用于浏览器会话恢复（需同出口 IP + 同 UA）。

**影响范围**：`internal/musereg`、`internal/models`、`internal/museproducer`、`internal/handlers`、`static/muse.*`、README。

### 2026-12-16 - Muse：老邮箱重跑卡在「Continue with your Meta Account」等三类失败修复

**问题（20:42–20:56 直连 JP 并发 3 重跑旧失败邮箱的实测）**：
1. 已有 Meta 账号的邮箱验证码后会先出「Continue with your Meta Account」选择页；`waitFrame(profile-form)` 不认这页 → 干等 120s 报「profile-form 超时未出现」（#8/#10/#13/#16）。
2. 验证码页红字 `We couldn't complete your login. Try again.` 没在瞬时错误表里 → 同样空等 120s（#9）。
3. #17/#18 连续硬拒触发 `noteRefusal` → `StopAll()` 把并发中的 #14 中途掐断（其 ctx 被 cancel → waitFrame 立刻退出，误报超时）。

**修复**：
- `waitFrame`：`profile-form` 等待期间自动 `clickContinueWithMeta`（点 Continue）→ `dismissOIDCDeadPage`（直连模式点错误页 Go Back）→ 已到落地页则提前返回；`run()` 资料循环遇到 `pf==nil` 且 classifyNow 命中 landing/login 时跳过资料页。
- `waitFrame` 瞬时错误表补 `couldn't complete your login` 与 `check what you entered and try again` → 立刻返回 `ErrRequestTransient`，走原地重点 Confirm / 换出口重试。
- `noteRefusal` 改为 `endTopUp()`（只停补新任务，不掐断在跑任务）；`StopAll` 仅用于手动停止。
- 新增 `dismissOIDCDeadPage`：Shifter 点顶栏「后退」，直连点 `auth.meta.com` 错误页里的 Go Back。

**影响范围**：`internal/musereg/flow.go`、`internal/museproducer/producer.go`、README。

### 2026-12-16 - Muse：工作区激活 + 验收；Cookie 只导 muse.ai 域

**问题**：导出的账号是「只注册未激活工作区」状态——`POST /api/auth/check` 返回 403 `{"type":"hatchAdmissionInvalidated","reason":"activation"}`，`GET /api/session` 返回 `{"status":"none"}`（没有 vm_id），导进号池没法用；且导出的 Cookie 混了 Twitter/LinkedIn/Facebook 等第三方域（重复 datr、__cf_bm），`cookie_header` 被污染。

**变更**：
- `internal/musereg/flow.go`：
  - 新增 `activateWorkspace` + `probeWorkspace` + `stepOnboarding`：落地 `ready` 并点 Continue 后（「Setting up Muse / Preparing…」）走完首次引导（自动填名字、点 Continue/Get started/Skip 等推进按钮），轮询验收 `POST /api/auth/check`（200 且 ok:true）与 `GET /api/session`（200 且 `status:"assigned"`，取 `vm_id`）；6 分钟超时；掉到年龄验证/等候名单立即失败。**注意 `/api/session` 激活后响应 1KB+（含 vms 数组），不能截断后再解析 JSON**（首版截 400 字导致 status 识别不到）。
  - `run()`：`ready` 落地后调用 `activateWorkspace`；未通过则落地记 `unactivated`，`Result.Activated=false`、`Result.ActivationDetail=接口摘要`。
  - `captureSession`：只保留 `muse.ai` / `.muse.ai` 域 cookie（`museCookieDomain`），`cookie_header` 只拼这些；缺 `hatch_sess`/`__Host-hatch_one_tap`/`hatch_native_auth_device`/`hatch_vml`/`datr` 时告警；session 里加 `activated`、`activation` 摘要。
- `internal/musereg/musereg.go`：`Result` 加 `Activated`、`ActivationDetail`。
- `internal/museproducer/producer.go`：新增 `case "unactivated"`（`register_failed` + note「工作区未激活…」，不导出）；`internal/prodcore` 归类「工作区未激活(需重试)」。
- `internal/handlers/muse.go`：`museSessionObject` 过滤非 muse 域 cookie 并重算 `cookie_header`（旧记录也按此规则过滤）；`normalizeSessionCookies` 兼容旧格式。
- 修复 #45（实际已激活但被旧截断逻辑误判）：`status=registered`，session `activated` 同步为 true。

**验证**：#45（ShifrinSutphin57@outlook.com）激活后实测 `auth/check` 200 ok:true、`session` status=assigned vm_id=d827b24b-…；导出 web：13 个 cookie 全是 muse.ai/.muse.ai（datr/ps_l/ps_n/wd/dpr/hatch_native_auth_temp/hatch_native_auth_device/_fbp/hatch_sess/__Host-hatch_one_tap/layout_state/theme/hatch_vml），cookie_header 仅 muse 域。

**影响范围**：`internal/musereg`、`internal/museproducer`、`internal/handlers`、`internal/prodcore`、README。

### 2026-12-16 - Muse：邀请码 + token 自动互邀（每号 3 名额、双方各 +1B token）

**背景**：Muse 邀请机制——每号一个邀请码（需 `POST /api/hatch/invite` 揭示才会在 GET 里出现），`max_uses=3`；新号兑码后双方各 +1B token（永不过期）；须注册后 48h 内兑，每号只能兑 1 次（`has_redeemed_invite_code`）；兑过码的号仍能揭示并分享自己的码（实测 #45 → `80A3AL`）。接口：`GET/POST /api/hatch/invite`、`POST /api/hatch/invite-code/redeem {code, supportsRedemptionStatus:true}` → `{"success":true,"redemptionStatus":"redeemed","waitlistStatus":"admitted"}`。实测 #45 兑 #46 的 `FZGDNP` 成功，`use_count` 1→`uses_remaining` 2。

**变更**：
- `internal/models/muse.go`：新增 `invite_code`、`invite_link`、`invite_max_uses`、`invite_use_count`、`invite_redeemed`、`referred_by` 列。
- `internal/musereg`：`Input.ReferrerCode/ReferrerEmail`；`Result.Invite*`；`setupInvite`（激活后：reveal 自己的码 → 读 invite → 若有推荐码且未兑过 → redeem → 回读 `has_redeemed_invite_code` 确认；兑换后自己的码若被隐藏则再 reveal）。
- `internal/museproducer`：`pickReferrer`（`status=registered`、`invite_code<>''`、`invite_use_count < invite_max_uses`，按 `invite_use_count asc, id asc` 均匀选；`invite_use_count+1` 预占，失败 `releaseReferrer` 回滚）；run 结束时写 invite 列；`InviteUseCount` 只增不减。
- `internal/handlers/muse.go`：导出（json/web/array）新增 `invite_code`、`invite_link`、`invite_max_uses`、`invite_use_count`、`invite_uses_left`、`invite_redeemed`、`referred_by`。
- 21 个已注册号按「环式」补领（全部成功，均 `has_redeemed_invite_code=true`）：#46 码被 #45 与 #1 兑；#2←#1、#3←#2 … #46←#44；#40 补领时已是已兑状态（未用 #39 的码，故 `referred_by` 置空）；#45 已兑 #46。用满情况：#46 被兑 2 次（剩 1 名额）；#1..#37、#40、#42、#44 各被兑 1 次（各剩 2 名额）；#39 的 `AE4WBD` 与 #45 的 `80A3AL` 未被兑（各 3 名额，供后续新号优先选用）。

**影响范围**：`internal/models`、`internal/musereg`、`internal/museproducer`、`internal/handlers`、README。

### 2026-12-17 - Muse：全协议注册（muse_proto）初版

**依据**：`MUSE_NETLOG` 抓包（成功轨迹 #55）确认注册链路全是 JSON 接口：`GET /`（datr）→ `POST /api/auth/native/restart {}`（下发 `hatch_native_auth_csrf/temp/device/state`；**CSRF = csrf cookie 的 `.` 前段**）→ `send-otp {contact_point,region}` → `confirm-otp {otp_code,remember_device,supports_muse_link_transparency,security_key_related_origins}`（返回 `tos.content_version`）→ `register-completion {date_of_birth,first_name,last_name,tos_content_version,remember_device}`（200 下发 `hatch_sess`/`__Host-hatch_one_tap`；403 `registrationBlocked`=拒）→ 跟 `GET /` 跳转判落地（`/access/disclosure|waitlist|verification`）→ `POST /api/hatch/accept-tos` → 轮询 `POST /api/auth/check` + `GET /api/session`（`assigned` 时下发 `hatch_vml`）→ 邀请接口。公共头：`X-Hatch-CSRF-Token`、`X-Hatch-Waterfall-Id`、`X-Hatch-Caa-Reg-Entry-Point: login_home`、`Origin: https://muse.ai`、`sec-fetch-site/mode/dest`、`sec-ch-*`（缺 Origin/sec-fetch 会 403 Forbidden）；页面 JS 写的 `wd`/`dpr`/`theme` 三个非鉴权 cookie 按抓包值补上；`login-options {}` 照做一次。

**实现**：
- `internal/musereg/proto.go`：`RegisterProto(ctx, in)`（net/http + 自建 `protoJar`：Set-Cookie 属性解析/Cookie 头/CSRF 提取/Cookie-Editor 导出）+ `getPageAbs` 手动跟跳转；流程同上，产出与浏览器版同构的 `Result`（含 `Session`、`AuthJSON`、`Invite*`、`Activated`）；错误语义：`ErrIPReused`、`ErrProxyUnreachable`、`RefusalError`（403→`registrationBlocked` 归 `signup_refused`/`signup_limited` 等）。
- `internal/museproducer`：设置 `muse_proto=1`（需 `muse_direct=1`）时 `run()` 调 `RegisterProto`（否则浏览器版）；失败/重试/IP 查重逻辑复用。
- `static/settings.html`：Muse 设置区加「全协议模式」开关。

**验证（2026-12-17 01:45–02:00）**：`restart` 201 → `send-otp` 201（收到码）→ `confirm-otp` 200（拿到 `tos.content_version`）全部通过；`register-completion` 连续 9 次 403 `registrationBlocked`（出口 KDDI/SoftBank/QTnet/DOCOMO/楽天），**同时间段浏览器模式 2/2 也被拒**（`can't create a new account`）→ 属凌晨风控高发时段，不能据此判定协议版更差；「建号成功 → 落地 → accept-tos → 激活 → 邀请」路径待成功注册后验证。

**备注/风险**：协议版缺真实 Chrome 的 TLS/HTTP2 指纹与页面 JS/埋点（`caa-events`/`falco`），若低峰期实测拒率明显高于浏览器，可再加 uTLS 指纹或补埋点；默认 `muse_proto=0`（浏览器为主），开关在设置页。

**影响范围**：`internal/musereg/proto.go`、`internal/museproducer/producer.go`、`static/settings.html`、README。

### 2026-12-17 - Muse：全协议注册打通（register-completion 403 → 成功建号+激活+邀请）

**问题**：全协议版 `restart/send-otp/confirm-otp` 都通，但 `register-completion` 一律 403 `registrationBlocked`（0/17，跨 JP/US 出口、跨时段），而同时段浏览器模式能过（#78/#80）。

**根因（逐项排除）**：
1. 缺浏览器 fetch 头（`Origin`/`sec-fetch-*`/`sec-ch-*`）→ `restart` 403；已补。
2. Go 默认 TLS + HTTP/1.1 冒充 Chrome → 风控拒；改 **uTLS（`HelloChrome_Auto`）+ `http2.Transport`**（`protoTransport`：socks5 拨号 + uTLS 握手 + h2）。
3. 请求过快（confirm→register-completion 同一秒）→ 加 `humanPause` 随机节奏（confirm→completion 10~14s，与抓包一致）。
4. 少了 `wd/dpr/theme` 与 **`_fbp`** cookie（像素脚本写；浏览器 confirm-otp 起带上）→ 按抓包补（`_fbp=fb.1.<ms>.<10位随机>`）。
5. 少了 `/api/auth/caa-events` 客户端漏斗事件（contactpoint_page_shown/focus/clicked、password_saving_start、registration_start、confirmation_start/next/success、birthday_start/next、create_attempt/success、login_success…）→ 按抓包结构重放（`caa`/`caaLoginEvent`/`caaRegState`/`caaConfirmState`）。
6. 建号后缺 **OIDC bootstrap**：`POST auth.meta.com/hatch/session/bootstrap/`（form `frl_access_token`，Document 头 `sec-fetch-*`/`Origin`/`Referer`）→ 302 `/oidc/callback?code=` → 302 `muse.ai/` → 307 `/access/disclosure`。跳过它时 `auth/check` 200 `ok:true` 但 `/api/session` 一直 `none`、VM 不分配；补上后激活 ~15s 通过。
7. `accept-tos` 后按浏览器加载 `GET /?activation_view=setup`，再轮询 `auth/check` + `/api/session`。

**实测（#88 ReveloCorne5360@outlook.com，09:13:37–09:15:24，KDDI 出口）**：`register-completion` 200 → OIDC bootstrap 200 落地 `/access/disclosure` → accept-tos 200 → `auth/check 200 ok:true` + `session assigned vm=65febf65-…` → 邀请码 `4WASSA`、兑 `SSQFMW` 成功 → registered；导出 10 个 muse cookie（含 `hatch_sess`/`__Host-hatch_one_tap`/`hatch_native_auth_device`/`hatch_vml`/`datr`/`_fbp`）；用导出 cookie 在独立浏览器复核：`auth/check` 200 `ok:true`、`/api/session` `assigned vm=65febf65-…`。

**限制/备注**：协议版只支持新号（`confirm-otp` 非 `completion_required` → 说明老邮箱已有 Meta 账号，报错提示关掉 `muse_proto` 用浏览器重登/补激活）；`#84`（中断）/`#85`（OIDC 400 时未回退）是修好前的半成品号（账号已建、未激活），可用浏览器模式重登补激活。风控仍是概率性的：`#87` 仍被 `registrationBlocked`（与浏览器同段被拒比例相当）。

**影响范围**：`internal/musereg/proto.go`（uTLS/http2、`_fbp`、caa-events、OIDC bootstrap、activation_view、老号守卫、`humanPause`）、README。

### 2026-12-17 - Muse：全协议支持老号重登/补激活（失败记录重试不再报错）

**问题**：失败记录过了「失败重试冷却」（`retry_cooldown_min`，默认 30 分钟，与 ChatGPT 等渠道同一套 `claimTargets` 逻辑）会被重新取来重试；但 Muse 的失败可能是「Meta 账号已建、只是没激活/被 challenge/中断」，此时邮箱已有 Meta 账号 → `confirm-otp` 返回 `account_selection_required`，全协议版原有守卫直接报错。

**修复**：按 Meta 的三种老号形态分别处理：
1. `confirm-otp` → `account_selection_required`（带 `accounts[]`，= 浏览器「Continue with your Meta Account」选择页）→ 取 `accounts[0].account_id` → `POST /api/auth/native/select-account`（返回 `{redirect_to,auth_meta_session}` 或 `{redirected,url}`）→ OIDC bootstrap → 落地。
2. `send-otp` → `has_muse_account=true` 且 `confirm-otp` 无 `registration_state`、直接返回 `auth_meta_session` → 跳过建号，直接 OIDC bootstrap → 落地。
3. 落地若在应用根路径 `https://muse.ai/`（已激活号重登，HTML 只有 `<title>Muse</title>`）→ `protoLanding` 判 ready；`accept-tos` 403 忽略；继续激活验收/邀请。
新增 `completeAndLand` / `landViaToken` / `protoFirstAccountID`，`oauthBootstrap` 的 Document 头（`sec-fetch-*`）修复 bootstrap 400。

**实测**：`#85`（建号成功但 bootstrap 400 未激活）→ `select-account` 老号重登 → `auth/check ok` + `session assigned vm=7cb1a4f8-…` → registered，邀请码 `09ANZA`；`#84`（被中断的半成品号）→ 直接 token 重登 → 根路径 ready → `accept-tos` 403（已接受）→ `session assigned vm=cbc536c5-…` → registered，邀请码 `KCIGF9` → 兑 `09ANZA`。两号导出 cookie 在独立浏览器复核：`auth/check` 200 `ok:true`、`/api/session` assigned（`#85` 无 `__Host-hatch_one_tap` 也正常，该 cookie 仅 one-tap 便捷用）。

**影响范围**：`internal/musereg/proto.go`（老号重登三形态、`protoLanding` 根路径、`oauthBootstrap` 头）、README。

### 2026-12-17 - Muse：被 Meta 挂起的号 fast-fail（checkpoint/challenge 终态不再重试）

**问题**：老号重登时被 Meta 挂起的号（`accept-tos` 返回 403 `{"type":"checkpointRequired","detail":"This account must complete a security checkpoint on the web.","checkpoint_url":…}`，如 #8/#10）会继续进入激活轮询：`auth/check=403 ok=false | session=200 status=unavailable` 每 4 秒刷屏、空等 10 分钟才超时，然后按「未激活」记失败；下个冷却周期还会再被重试一遍。

**修复**：
- `proto.go`：`accept-tos` 非 200 时识别 `checkpointRequired` → 立即 `Landing="checkpoint"` 返回（日志带 checkpoint_url，可人工去网页过安全验证）；`waitActivation` 里 `auth/check` 403 若为 checkpoint 或 `reason != activation` → 立即中止，不再空等。
- `producer.go`：新增 `Landing="checkpoint"` 落 note「账号已创建但被 Meta 要求安全验证（checkpointRequired，需网页人工完成）」；新增 `deadRetryNotes`（challenge / checkpoint 两类 note）+ `deadRetryCond()`，`claimTargets` 与 `hasCoolingFailure` 排除这两类终态失败，不再自动重试。

**实测**：#8、#10（Dec-16 早上的挂起号）重试 → 老号重登 → `accept-tos` 403 checkpointRequired → ~15 秒内 fast-fail 并写入 checkpoint note（原来要空等 10 分钟）；验证 `claimTargets` 排除逻辑：dead-note 排除 4 个（#8/#10/#21/#25），其余 54 个普通失败仍可重试（注：首版 dead-note 条件误用 AND，导致 #8/#10 又被重提；已改为 OR/NOT 并 SQL 复核，之后 8 个 checkpoint/challenge 死号全部排除）。

**影响范围**：`internal/musereg/proto.go`（accept-tos checkpoint、waitActivation 早退）、`internal/museproducer/producer.go`（checkpoint landing、deadRetryNotes 排除）、README。

### 2026-12-17 - GPT 纯协议注册卡死：Node Sentinel 管道双向死锁 + 硬超时兜底

**现象**：13:17:52 的 GPT 批次（目标 10）5 个成功（13:18:51–13:20:04），5 个卡在「5 在跑」1.5 小时以上：`#203/#208/#213` 日志停在「验证码已发送，等待收件」，`#225/#231` 停在「提交资料（…）」；app 无任何外连 TCP、CPU 空闲；produce 永远 `running=true`。
**定位**：5 个卡死任务全部阻塞在 **Node Sentinel 子进程（sentinel_node.js）的管道 IPC** 上 —— 杀掉 node 进程对后，对应记录 7 秒内报错结束，5/5 一一对应。根因是 Go↔Node 双向管道死锁：Go 只在等消息时读 stdout（旧 `readMsg` 每次临时起 `Scan` 协程，超时后遗留协程还会和下一次抢同一个 `bufio.Scanner`），`writeMsg` 写 stdin **没有超时**；node 的输出（SDK 日志 / Session Observer 快照）把 stdout 写满后 node 停读 stdin → Go 卡死在 `stdin.Write`；`attemptCtx` 8 分钟超时救不了（卡点不检查 ctx），并发槽被永久占用。
**修复**：
- `internal/codexreg/sentinel_node.go`：node 启动后起**常驻读协程**持续 drain stdout（JSON 行进 1024 缓冲 channel，非 JSON 行忽略）；`readMsg` 改从 channel 取（ctx/timeout，先取已缓冲消息，`readEnd` 处理退出）；`writeMsg` 加 20s 超时，超时/僵死 `kill()` node 并报错。
- `internal/producer/producer.go`：`run()` 每个任务加 `jobHardTimeout = 35min` 硬超时兜底，到点强制按失败收尾、释放 inflight 与并发槽（`sem` 用 `sync.Once` 防重复释放），编排循环不会再永远「N 在跑」。
**验证**：重建重启后跑 count=2：`#422 VickieFox4760`、`#421 LauraRodriguez4497` 均注册成功（14:50:13 / 14:50:27），node 进程自动退出无残留；5 个卡死记录已是 `register_failed`（可重试，均未建到号），无 `registering` 残留。
**影响范围**：`internal/codexreg/sentinel_node.go`、`internal/producer/producer.go`、DESIGN。

### 2026-12-18 - 临时邮箱注册（Cloudflare cloudflare_temp_email，GPT 自动模式 + 邮箱管理批量生成）

**背景**：用户已在 Cloudflare 上部署临时邮箱 Worker（`cloudflare-temp-email-101792` → `https://temp-email-api.101792.xyz`，收件域名 101792.xyz / 958408.xyz / 2607001~2607006.xyz 等 8 个；另有 `cloudflare-temp-email-745862` → `https://temp-email-api.745862.lat` 与 `mail-catcher`）。要能用临时邮箱地址注册，省掉 Outlook 邮箱池。
**API（v1.7.0，已实测）**：`POST /api/new_address {name,domain,enablePrefix:true}` → `{jwt,address,password,address_id}`（JWT 永久有效，作为该地址收信凭据）；`GET /api/mails?limit=&offset=`（`Authorization: Bearer <jwt>`）→ `{results:[{id,message_id,source,address,raw,created_at}],count}`，`raw` 为完整 RFC822 原文；`GET /api/settings`（Bearer）验 JWT；`GET /open_api/settings` 拿域名列表。

**实现**：
- 新增 `internal/tempmail`：API 客户端（NewAddress/List/Verify/Domains）+ raw MIME 尽力解析（Subject/From、base64/quoted-printable/multipart、RFC2047 解码）+ 验证码提取 `ExtractCode`（code/验证码/verification 附近 6 位 → 独立 6 位）；单测覆盖。
- `internal/mailfetch`：`IsTempMail`（Provider=temp-mail 或 ClientID 是 http(s) 基址 + RefreshToken=JWT）；`ListMessages/GetMessage/Verify` 走临时邮箱分支 —— 所有渠道与邮箱管理"取件"自动可用（各生产者 Account 构造补上 Password/Provider 透传）。
- `internal/handlers/mailbox.go`：`POST /api/mailboxes/temp-mail {count,domain?,note?}` 批量生成随机地址入库（`Provider=temp-mail`、`ClientID=API 基址`、`RefreshToken=JWT`、`Status=verified`）；邮箱管理页新增「生成临时邮箱」按钮。
- `internal/producer/producer.go`（GPT）：`temp_mail_auto=1` 时 `nextJob` 每个新任务自动新建一个一次性临时地址当母号（失败不重试，下次再新建）；Pass 2 裂变跳过临时邮箱（每个地址只有自己的收件 JWT，不做 +别名）；收码 Account 补 Provider/Password。
- **全渠道**：`internal/prodcore/tempmail.go` 抽公共 `NewTempMailbox` / `TempMailAuto`；Grok / Adobe / Leonardo / Lovart / Devin / Muse 的 `claimTargets` 在 `temp_mail_auto=1` 时同样先新建临时地址再 `claimOne`（创建失败回退普通邮箱池）。这些渠道本来只取母号（不做 +别名裂变），所以每个临时地址=一个号。
- `static/settings.html`：新增「临时邮箱」卡：`temp_mail_api`、`temp_mail_domain`（留空用服务默认域名）、`temp_mail_auto` 开关（load/save 已接）。

**实测**：设置 `temp_mail_api=https://temp-email-api.101792.xyz`、`temp_mail_domain=101792.xyz`、`temp_mail_auto=1` → GPT 批次 count=2：自动建临时地址 #284/#285 → OpenAI 验证码正常送达临时邮箱并被读取（12:15:42/12:15:58 验证码通过）→ 两个号都注册成功（`#438 tmpmham215sohm@101792.xyz`、`#439 tmposzg2f259ov@101792.xyz`，12:16:13 / 12:16:36）。邮箱管理「生成临时邮箱」2 个也成功（#282/#283），`/api/mailboxes/:id/messages` 正常取件。

**多 Worker / 多域名（严格按填写）**：`temp_mail_api`、`temp_mail_domain` 均支持逗号/空格分隔多个值，**填了哪些就只用哪些**：`Endpoints` 只用填写的 API；填写的域名必须属于该 Worker 的可用域名列表（否则跳过该 Worker），**不会自动补上 Worker 的默认域名**；域名留空 = 不指定域名、交给 Worker 按它的默认域名分配；`NewAddressAny` 随机打乱 (API,域名) 组合逐个尝试、失败换下一个；地址入库时 `ClientID` 记实际成功的 API。设置：`temp_mail_api=https://temp-email-api.101792.xyz`（只用 101792 这个 Worker）、`temp_mail_domain=101792.xyz`。实测（严格模式）：生成 2 个均为 `@101792.xyz`；GPT 批次 count=3 用 `101792.xyz` 3/3 成功（此前多域名测试：2607004/2607006/101792 也 3/3 成功，说明这些域名本身可用，但按用户要求只填 101792.xyz）。另注：新建地址接口对 Python 默认 UA 会 403（Cloudflare WAF），我们客户端带 Chrome UA 正常。

**Muse 为什么注册不了（2026-12-18 排查）**：现象——Muse 用临时邮箱的 4 次尝试（#89/#90/#91 用 101792.xyz、#92 用 745862.lat）全部在 `register-completion` 被 Meta 拒（日志 "registrationBlocked"）；而 send-otp 201、验证码正常收到并读出、confirm-otp 200 都通过，代理出口是日本未使用过的新 IP。对照（`temp_mail_auto=0`，Outlook 邮箱）：#93 失败（同样 registrationBlocked）、#94 **成功**（12:48:17 register-completion 200 → OIDC bootstrap → 接受条款 → 邀请兑换 → registered 12:49:06）。结论：不是流程/验证码/代理问题，而是 **Meta 对一次性/临时邮箱域名（以及 tmp 前缀+随机乱码本地部分）的风控**；Outlook 仍能出号（约 50% 成功率，与之前一致）。修复：`museproducer.claimTargets` 不再自动用临时邮箱（自动模式改为 `muse_temp_mail=1` 才开，默认关），并在选号时排除 `provider='temp-mail'` 的邮箱（ChatGPT 账号来源和邮箱池来源都排除）；Muse 仍从 Outlook 邮箱池取号。其它渠道（GPT/Devin 实测成功）不受影响。

**其它渠道实测**：Devin（count=1）**成功**：自动建临时地址 #288 → 验证码送达并被读取（12:27:35）→ 建号成功 `#123 tmpoaflbv3okj2@101792.xyz`（12:27:43，自检会话有效）。Muse（proto，count=1）跑通全链路：自动建临时地址 #286/#287 → Meta 验证码正常送达临时邮箱并被读取（12:26:53）→ confirm-otp 200 → register-completion 被 `registrationBlocked` 风控拒（两个地址都被拒；Muse 当时整体 45 成/43 败，无法区分是一次性域名还是环境风控；Muse 用临时域名需再观察）。Grok/Adobe/Leonardo/Lovart 未实测（近期无数据），共用同一套 mailfetch 取码 + claimTargets 自动建号逻辑。切换 Worker 只要改 `temp_mail_api`/`temp_mail_domain`（如 `https://temp-email-api.745862.lat` + `745862.lat`）。
**影响范围**：`internal/tempmail/*`（新增）、`internal/mailfetch/{temp.go 新增,outlook.go}`、`internal/handlers/mailbox.go`、`internal/producer/producer.go`、各 producer Account 构造、`main.go`、`static/{settings.html,mailboxes.html,mailboxes.js}`、README/DESIGN。
