# chatgpt-register

> **ChatGPT 账号自动注册管理台** · 协议主流程 + 官方 Sentinel SDK · 凭据真实验证后出库

---

🌐 **生图站** [vividai.run](https://vividai.run) &nbsp;|&nbsp;
👥 **QQ 交流群** [1106849765](https://qm.qq.com/q/1106849765) &nbsp;|&nbsp;
🐧 **QQ** 1114639355 &nbsp;|&nbsp;
🛒 **小店** [pay.ldxp.cn/shop/chiyi](https://pay.ldxp.cn/shop/chiyi) &nbsp;|&nbsp;
✉️ **邮箱** [vividairun@gmail.com](mailto:vividairun@gmail.com)

---

## ✨ 核心优势

| 🔐 真实授权验证 | ✅ 全自动零干预 | 🔁 母号裂变子号 |
|:---:|:---:|:---:|
| 注册关键动作使用 OpenAI 官方 Sentinel SDK，注册和导出均以真实 backend-api 探针为准 | 验证码自动从邮箱读取，全流程零手动操作 | 每个邮箱注册 1 个母号 + N 个别名子号；别名天然有关联风险，默认应保守使用 |

| 🌐 代理池轮转 | 📊 可视化管理台 | 📦 Go 服务部署 |
|:---:|:---:|:---:|
| 内置代理池按账号轮转，多 IP 并发注册不封号 | 毛玻璃风格 UI，实时仪表盘 + 执行日志可视化 | Go 二进制内置管理界面，按渠道准备 Node.js 或 Chromium 运行环境 |

---

## 🤖 纯协议注册——技术亮点

> 注册以 Chrome 146 PSK TLS/HTTP2 客户端完成 HTTP 主流程；官方 Sentinel SDK 在 Node 假浏览器里执行，fetch 走同一条协议 TLS，不开 Chrome。失败即中止，不会本地伪造。假浏览器会在页面加载时启动官方的 Session Observer 收集器，并按真人节奏合成鼠标/键盘事件，环境字段（navigator / localStorage / 文本盒模型 / 屏幕 DPR）与真实 Chrome 逐项对齐——否则账号会在注册后 6~16 分钟被异步撤销 access token（`token_revoked`）。出口 IP 归属地决定语言/时区，完整 Cookie 会话与 access token 会保存。导出直接使用库存凭据，不在下载时走代理；测活仍单独检查。

### 注册全流程（全自动，无需人工）

```
查出口 IP 归属地 → 按地区决定语言 / 时区
    ↓
Chrome TLS 指纹直连 chatgpt.com → 首页 → /auth/login_with → providers / csrf → signin → authorize（自动发出邮箱验证码）
验证码页 / 资料页加载时，Node 假浏览器调用官方 Sentinel SDK 的 init(flow)，Session Observer 开始观察，
等待期间做稀疏的鼠标漂移（Windows Chrome 146 环境，网络走协议 TLS）
    ↓
实时监听邮箱，自动读取 6 位验证码；在页面上停留 14~32 秒后，按真人节奏点输入框、逐位输入、点提交并签发 token
（每轮最长等待 1 分钟，未收到新验证邮件时协议引擎自动重发一次）
    ↓
补全资料（姓名/生日）→ 回调换取会话 → 取 accessToken
    ↓
保存登录 Cookie 与 accessToken，并记录注册 UA / 出口 IP / 地区 / 代理（不注册 Agent Identity）
    ↓
导出 ChatGPT 账号凭据 JSON
    ↓
写入数据库，账号状态更新为「已注册」
```

### 关键技术点

| 特性 | 说明 |
|------|------|
| **协议主流程** | `internal/codexreg/protocol.go`：bogdanfinn tls-client 完成 CSRF→authorize→邮箱 OTP→create_account→callback→session；官方 Sentinel 由 Node 假浏览器执行 SDK 签发，识别到旧伪 token 立即失败。CF challenge 会映射为临时/IP 风控错误 |
| **屏幕随机化** | 每次注册随机一套常见桌面分辨率写入会话画像，账号之间不共用同一屏幕指纹 |
| **网页会话持久化** | 保存 ChatGPT/OpenAI 域的完整 Cookie（含 domain/path/httpOnly/secure/expiry），可导出并恢复真正的 `chatgpt.com` 登录会话；access token 仅作为会话派生凭据保存 |
| **验证码自动读取** | 直接对接邮箱 API（Outlook/Gmail），每 5 秒轮询一次，无需人工复制粘贴 |
| **GeoIP 自动对齐** | 注册前检测代理 IP 归属地，自动设置匹配的语言 / 时区 / 坐标；注册 UA、出口 IP、地区、代理写入 `auth_data`，下游用号时可沿用 |
| **会话与 AT 双状态** | 页面分别显示“账号/长期凭据”与“当前 access token”；绿色 AT 只能来自真实 `/backend-api/conversation/init` 授权探针，Cookie 会话存在、JWT `exp` 未到或注册成功都不等于 AT 有效 |
| **IP 拦截识别** | Cloudflare challenge、auth 限流都识别为「出口 IP 被拦」，自动换住宅 IP 重试 |
| **官方 Sentinel** | Node 假浏览器执行官方 SDK；拿不到真实 token 或识别到旧伪 token 都会让注册失败 |
| **会话观察器（so）** | 官方 SDK 的收集器监听 keydown / pointermove / click / scroll / paste / input / wheel。假浏览器在页面就绪时启动它，并合成真人的输入事件；日志里会打印 `Session Observer so_window=… keydown=… pointermove=…`，零交互的快照会直接拒绝提交 |
| **环境指纹对齐** | dx 程序会量隐藏 div 的文字盒子、枚举 `localStorage` 键、读 `navigator` 原型等；假环境按真实 Chrome 实测数据补齐（`scripts/font_metrics.js`、`scripts/nav_keys.js`）。`t` 若只剩一条报错文本会直接失败，不提交 |
| **请求头对齐** | sec-ch-ua 的 GREASE 品牌按 Chrome 算法生成，只发 3 个低熵 Client Hints，HTTP/2 线上头的集合、取值与顺序逐项对齐真实 Chrome |
| **并发安全** | GPT 并发跟随设置里的「最大并发数」，默认 45 秒错峰启动，每个任务独立 TLS 会话和 Node Sentinel 进程 |

---

## 截图预览

| 仪表盘 | GPT 注册 |
|:---:|:---:|
| ![仪表盘](./screenshots/dashboard.png) | ![GPT 注册](./screenshots/accounts.png) |

| 执行日志 | 邮箱管理 |
|:---:|:---:|
| ![执行日志](./screenshots/accounts-log.png) | ![邮箱管理](./screenshots/mailboxes.png) |

| 邮件取件（自动读取验证码） |
|:---:|
| ![邮件取件](./screenshots/mailboxes-mail.png) |

---

## 🏗️ 项目架构

```
chatgpt-register/
├── main.go                  # 入口：Gin 路由注册 + 静态文件嵌入
├── internal/
│   ├── auth/                # JWT 鉴权服务（单 token、自动续期、落库）
│   ├── browserboot/         # Rod 浏览器生命周期（浏览器注册渠道使用，GPT/Grok 协议注册不启动）
│   ├── chatgptauth/         # ChatGPT 凭据刷新、真实探针与安全出库
│   ├── codexreg/            # ChatGPT 纯协议注册
│   │   ├── protocol.go      # 协议注册（Chrome TLS 指纹直连 auth.openai.com）
│   │   ├── sentinel_browser.go # 官方 Sentinel 签发入口（只走 Node 假浏览器）
│   │   ├── access_token.go  # Web Session / OAuth 刷新与 backend-api 探针
│   │   ├── codex.go         # accessToken 元数据解析
│   │   ├── geoip.go         # IP 归属地检测（代理验证）
│   │   └── codexreg.go      # 注册任务入口（只走协议引擎）
│   ├── adobereg/            # Adobe(Firefly) 注册核心逻辑（独立浏览器自动化）
│   ├── adobeproducer/       # Adobe 批量注册调度器（复用邮箱池自动取码）
│   ├── lovartreg/           # Lovart 纯协议注册（Turnstile + 邮箱验证码，无浏览器）
│   ├── lovartproducer/      # Lovart 批量注册调度器（复用邮箱池自动取码）
│   ├── db/                  # SQLite 数据库初始化（纯 Go 驱动，无需 CGO）
│   ├── emailalias/          # 邮箱别名生成（裂变子号）
│   ├── handlers/            # HTTP 接口层（Gin Handler）
│   │   ├── auth.go          # 登录 / 改密接口
│   │   ├── registration.go  # 账户 CRUD + 日志 + 截图接口
│   │   ├── adobe.go         # Adobe 注册 CRUD + 生产 + 三种 Cookie 导出
│   │   ├── lovart.go        # Lovart 注册 CRUD + 生产 + 三种导出 + 测活
│   │   ├── produce.go       # 批量生产控制（启动 / 状态 / 停止）
│   │   ├── mailbox.go       # 邮箱 CRUD + 取件接口
│   │   ├── proxy.go         # 代理测试接口
│   │   └── settings.go      # 系统设置接口
│   ├── mailfetch/           # 邮件取件（自动读取验证码）
│   ├── models/              # GORM 数据模型（Admin / Registration / Grok / Adobe / Leonardo / Lovart / Mailbox / Setting）
│   └── producer/            # 批量注册调度器（并发控制 + 裂变策略）
└── static/                  # 前端静态页面（嵌入二进制，无需 Web 服务器）
    ├── dashboard.html        # 仪表盘
    ├── accounts.html/js      # GPT 注册
    ├── mailboxes.html/js     # 邮箱管理
    ├── settings.html         # 系统设置
    ├── adobe.html/js         # Adobe(Firefly) 注册管理
    ├── lovart.html/js        # Lovart 注册管理
    ├── login.html            # 登录页
    ├── layout.js             # 公共布局 / 侧边栏
    └── style.css             # 毛玻璃主题 CSS（35KB 精心打磨）
```

**技术栈：** Go · Gin · GORM · SQLite（纯 Go 驱动）· go-rod · JWT · 原生 H5

---

## 🚀 快速开始

GPT 注册需要 PATH 中可用的 Node.js，以及随程序分发的 `scripts/` 目录；浏览器注册渠道还需要 Chrome/Chromium。请按启用的渠道准备运行环境。

### 方式一：直接运行（推荐）

下载 Release 中对应系统的可执行文件，双击运行或：

```bash
# Windows
./chatgpt-register.exe

# Linux
./chatgpt-register-linux
```

浏览器打开 [http://localhost:9000](http://localhost:9000)

### 方式二：源码运行

```bash
git clone https://github.com/yourname/chatgpt-register
cd chatgpt-register
go run .
```

### 方式三：自行编译

```bash
# Windows
go build -o chatgpt-register.exe .

# Linux
GOOS=linux go build -o chatgpt-register-linux .
```

### 自定义端口

```bash
ADDR=8080 ./chatgpt-register.exe
```

> 数据保存在同目录 `adskull.db`，已加入 `.gitignore`，请勿提交。

---

## 🔐 登录

- 默认账号：`admin` / `admin123`
- 首次登录后请立即在「系统设置」修改密码（密码长度 > 6 位）

**JWT 安全机制：**
- Token 有效期 **24 小时**，签发超过 2 小时自动续期（响应头 `X-New-Token` 下发）
- Token 全局唯一：重新登录 / 改密 / 续期均会使旧 Token 立即失效
- Token 落库持久化，进程重启后无需重新登录

---

## 📋 功能说明

### Grok 邮箱注册

Grok 跟随官网的 JSON 注册流程，通过 Node.js 执行官网 Castle SDK，发送验证码、验证邮件、创建账号共用同一 HTTP 会话。只在取得有效 SSO 后标记注册成功；2Captcha 配置仍用于官网要求的 Turnstile。

若上游返回 `account:email-signup-unavailable`，页面明确提示邮箱注册暂不可用并停止本批次自动补任务，不再误报已发码或无限等待邮件。修复已部署，两个邮箱实测均收到这一官方拒绝；线上批量入口单号验证已确认任务停止、无自动补号且不保存伪成功凭据。尚未完成新版流程的成功注册验收，需要上游恢复邮箱注册后复验。响应读取已修正重复 gzip 解压造成正文开头丢失的问题，已验证真实 gzip 与已解压响应均保留完整正文。

### 批量生产（核心功能）

1. 在「邮箱管理」导入邮箱（支持批量 CSV 导入）
2. 在「系统设置」配置并发数、裂变数量，以及各渠道独立的代理 API 和开关
3. 在「仪表盘」点击「生产」，设置目标数量，一键启动
4. 实时查看进度、成功率、执行日志和注册截图

**裂变策略：** 每个邮箱先注册母号（用邮箱本身地址），母号成功后用 plus addressing 别名（`email+001@…`）注册裂变子号，每个邮箱最多 `1 + 裂变数量` 个账号。注册失败自动补单直到达标。

### 邮箱管理

- 状态四态：`待验证 / 验证中 / 验证失败 / 已验证`
- 导入后由服务端 10 并发后台认证；关闭页面或重启服务后会自动继续
- 支持重新认证所选邮箱、仅认证失败邮箱或全部邮箱，无效凭据立即失败，临时网络错误自动重试
- 邮箱管理、GPT 注册和仪表盘列表均提供带二次确认的“全部删除”操作
- 「取件」弹窗：3 秒轮询实时收件，sandbox iframe 隔离展示邮件内容
- 支持 Outlook（需填 `client_id` + `refresh_token`）：自动识别 OAuth 权限并选择 Microsoft Graph 或 Outlook IMAP XOAUTH2，兼容两类刷新令牌
- **临时邮箱（Cloudflare cloudflare_temp_email）**：在「系统设置 → 临时邮箱」填 `temp_mail_api`（Worker 自定义域名，可填多个逗号分隔随机轮换；**填了哪些就只用哪些**，如只填 `https://temp-email-api.101792.xyz` 就只走这个 Worker）、`temp_mail_domain`（收件域名，可填多个逗号分隔随机轮换；**只使用填写的域名，不会自动加上 Worker 的默认域名**；留空 = 不指定域名、由 Worker 按自己的默认域名分配）并打开「所有渠道生产自动使用临时邮箱」。开启后**所有用邮箱池的渠道（GPT / Grok / Adobe / Leonardo / Lovart / Devin / Muse）**每开一个任务就自动新建一个一次性地址（`Provider=temp-mail`、`ClientID`=API 基址、`RefreshToken`=地址 JWT）当母号用，验证码从临时邮箱 API 读取，不再从邮箱池挑号；GPT 的 `+别名` 裂变对临时邮箱不适用（一个地址出一个号）。也可在「邮箱管理」点「生成临时邮箱」批量生成 1~50 个当普通邮箱用（「取件」弹窗同样能看临时邮箱邮件）。**Muse 例外**：Meta 对一次性邮箱域名风控很严（2026-12-18 实测临时邮箱 4/4 被 `registrationBlocked`，同时段 Outlook 对照 2 次 1 次成功），Muse 生产默认不走临时邮箱（也不从池里挑临时邮箱，仍用 Outlook 邮箱池），除非单独设 `muse_temp_mail=1` 才允许自动建临时地址

### Adobe 注册（Firefly 免费生图/生视频，独立模块）

与 ChatGPT / Grok 注册完全分开，独立页面「Adobe 注册」、独立数据表 `adobe_registrations`、独立路由 `/api/adobe/*`，注册目标为 Adobe 账号（免费即可用 Firefly 免费额度）。

- **自动流程**：默认通过协议创建账号、密码登录、验证邮箱并保存 IMS Cookie；仅在需要补做邮箱身份核验时恢复浏览器，不采集 ARP。
- **验证码自动读取**：复用现有邮箱池（同 Grok 自动模式），按发件人/主题/正文特征筛出 Adobe 邮件并提取 6 位码，每条记录独立记录所用邮箱。
- **人机校验（Arkose）**：Adobe 每次建号都会跑 Arkose，但多数时候**不出题**——要么会话直接免题（`sup=1`），要么校验框全屏显示十秒左右后自行完成。流程以建号接口 `POST /signin/v2/accounts` 的真实返回为准（`200` 即账号已建成），不会因为“没等到谜题”就判打码失败。
  - **反检测（提高免题概率）**：Arkose 是否出题取决于风险分，所以注册用的无头 Chrome 做了和 Gmail 渠道同一套反检测——`navigator.webdriver=false`（`--disable-blink-features=AutomationControlled`）、UA 品牌补上 `Google Chrome`、抹掉 `$cdc_` 痕迹、WebRTC 不漏真实 IP、浏览器时区/定位/语言对齐到代理出口国家、无头也尽量用真 GPU（`--use-angle=d3d11`，避免 WebGL 报 SwiftShader）。这些让会话更像真人、更容易被免题放行。指纹干净后，是否出题主要就看**出口 IP 的信誉与地区**了。
  - **真出题时默认换代理重碰免题**（`adobe_arkose_reroll`，默认开）：实测真出题时 2Captcha/YesCaptcha 极少解得开，死磕一轮要五六分钟还多半失败。此时账号尚未创建，直接换一条干净住宅 IP 重开、再碰一次“免题”，通常更快更稳（最多重开 6 次）。关掉该开关则改回坚持打码。
  - **坚持打码时**：先试 YesCaptcha、再 2Captcha（需填一条公网可访问的「2Captcha 打码代理」）。game-core iframe 的 URL 作为 pageurl，token 以 Arkose 完成事件回送给页面；`UNSOLVABLE` 自动重提。打码服务“返回了 token”不代表 Adobe 认它：建号接口回 `captcha_required` 即视为被拒，随即换另一家；YesCaptcha 的 FunCaptcha token 连续 2 次被拒后本次运行内直接用 2Captcha。取结果时的网络抖动（超时/网关 5xx）不会作废整次打码。
  - **想进一步提高免题率**：用更干净、使用频率更低的住宅代理，并让出口国家匹配要注册的地区（Arkose 按出口地区选风控集群，同一批 IP 短时间内大量注册会被提高风险分）。
- **代理不通时自动换代理**：出口探测失败、注册页一直停在加载动画、或 Arkose 在这条出口上加载不出来（页面在没有校验结果的情况下提交被拒）时，此时尚未建号，自动换一条代理重试（最多 3 条），不计入该邮箱的失败冷却。
- **已建号不丢号**：建号接口一旦返回成功，后续任何一步出错（核验页打不开、读邮箱超时、任务被停止或超时）都会尽量保存已登录的会话；身份核验首次未过会再试一次，仍未过的号标为失效，可用「救回」补过。
- **不会卡死**：单次注册上限 12 分钟，页面操作全部跟随任务取消；页面卡住时任务会正常收尾并释放并发槽位。
- **批量生产 / 单个注册 / 停止 / 日志 / 失败截图 / 删除**：与 Grok 页面一致。
- **登录会话与生图会话**：注册端只保存 Cookie，通过 cookie→token 交换检查登录有效性，不采集或要求 ARP；2api 等下游在实际生成时维护 access token、ARP 和请求参数。
  - 保留 Adobe 邮箱身份核验（ride）；仅在需要该核验时恢复浏览器，不再等待 Firefly/Sherlock SDK。
  - 历史缺 ARP 的失败账号保留 Cookie，重试或测活通过后恢复为已注册；本地 Cookie 已丢失的账号仍需要重新登录恢复，不能只因取消 ARP 就判为有效。
  - 登录有效不表示具有 GPT Image 2 权限或剩余额度，生成能力应由下游实际验证。
- **Cookie 导出（三选一，导出即出库）**：
  - **Cookie 字符串**：`k=v; k=v; ...`（单账号 `.txt`，多账号打包 `.zip`）
  - **Cookie JSON 对象**：含 `email` / `cookie` / `ims_sid`，不再附带旧 ARP 令牌（单账号 `.json`，多账号 `.zip`）
  - **Cookie 数组（多 Adobe 批量）**：所选账号合并为单个 `.json` 数组
- **安全**：列表接口不返回 `auth_data`（`json:"-"`），日志与截图不含验证码或 Cookie 明文；Cookie 仅通过上述导出接口、且仅对已注册记录开放。
- **相关设置键**：`adobe_headless`（无头）；并发跟全局 `max_concurrency`，代理使用「渠道代理」里的 Adobe 独立配置。

### Lovart 注册（纯协议，无浏览器）

独立页面「Lovart 注册」、独立数据表 `lovart_registrations`、独立路由 `/api/lovart/*`。Lovart 没有密码注册，首次邮箱验证码登录即创建账号。

- **全协议流程**：Chrome TLS 指纹客户端直连 `www.lovart.ai` → 2Captcha 解 Turnstile（sitekey 取自站点运行配置）→ `sendLoginEmailWithCode` 发码 → 自动读取邮箱 6 位码 → `loginByEmailWithCode` 登录 → `/actions/login` 写入站点 Cookie → `getUserInfo` 真实探针确认会话。
- **二次风险验证**：登录返回 `challengeToken` 时自动走邮箱挑战（`auth/challenge/send` → `verify/login`），短信挑战会明确报错而不是静默失败。
- **批量生产 / 单个注册 / 停止 / 日志 / 删除**：与其它平台页面一致，复用邮箱池自动取码，失败地址按 `retry_cooldown_min` 冷却后重试。
- **导出（三种格式，导出即出库）**：Cookie 字符串 / Cookie JSON / Cookie 数组；JSON 同时包含 `access_token`、`refresh_token`、过期时间与带元数据的 Cookie 列表。
- **测活**：用 `accessToken` 请求 `user/getUserInfo`，过期时自动用 `refreshToken` 刷新；只把明确的 401/403 判死，网络/429/5xx 记为 unknown。
- **渠道代理**：使用「渠道代理」里的 Lovart 独立配置；并发跟全局 `max_concurrency`。
- **风控说明**：Lovart 对自动化注册/生图的风控较严。直连服务器/机房 IP 注册的账号登录正常，但首次提交生图任务常返回 `1200000400 GenerationFrozen`（页面显示「账号异常，限制发起任务」，默认 30 分钟）。实测用固定住宅代理注册的账号可以成功出图（如 `fal/flux-2-pro`，1024×1024，约 4 credits）；建议 Lovart 渠道使用固定住宅代理（优先 list 模式），并尽量让注册与后续生图保持同一出口 IP，避免短时间连续切换 IP 或批量提交任务。
- **生图接口备注**：`POST https://lgw.lovart.ai/v1/generator/tasks`，需 `token`、`X-Send-Timestamp`、`X-Req-Uuid`、`X-Client-Signature`（签名由站点 `signature_wasm_bg.wasm` 生成）；任务结果通过 `GET /v1/generator/tasks?task_id=...` 查询。

### Muse 注册（muse.ai，浏览器注册，独立模块）

独立页面「Muse 注册」、独立数据表 `muse_registrations`、独立路由 `/api/muse/*`。Muse 无密码账号：邮箱 → 验证码 → 姓名/生日资料，按落地页判定注册结果（`ready` 成功 / `waitlist` 等候区 / 登录页视为失败）。

- **出口有两种模式**：
  - 默认经 `shifter.io` 网页代理按国家（默认 `jp`，Shifter 支持 jp/tw/sg/kr/us/uk/mo）打开 muse.ai，自动点过 Shifter 人机验证。**注意：走 Shifter 时注册请求由 Shifter 的通道发出，Meta 看到的是 Shifter 的共享出口 IP，浏览器里配的住宅代理不起作用。**
  - `muse_direct=1` 直连模式：不经 Shifter，浏览器直接用「渠道代理 → Muse」的住宅代理访问 muse.ai，此时住宅代理才是 Meta 真正看到的出口。未配置 Muse 渠道代理时自动回退 Shifter。
- **拒绝态识别与归因**：识别中/英「你目前无法创建新账户、操作过于频繁、邮箱不可用、验证码不正确」等文案（弹窗优先），命中立即停手并按 `被风控拒绝[signup_refused]` 记录到 note，不再白等超时；连续 2 个账号被硬拒会自动停批（避免把整批出口 IP 烧掉）。
- **出口 IP 查重**：`muse_exit_ips` 表记录用过的出口 IP，一个出口只建一个号。走 Shifter 撞 IP 时点「结束会话」重开（最多 3 次）；直连模式撞 IP 时换一个渠道代理重试（最多 3 次）；换不到就失败退出。
- **比特浏览器优先**：本地 BitBrowser API（默认 `http://127.0.0.1:54345`，设置键 `muse_bitbrowser_api`）可用时按国家建指纹 profile（清 Cookie/缓存、关 WebRTC；直连模式下把渠道代理写进 profile）；不可达自动回退 rod 启动器（同样支持代理，带认证时走本地认证桥）。
- **自动填表**：邮箱（真实键入逐字符校验）→ 验证码（邮箱池按收件人精确匹配取码）→ 姓名/生日下拉选择（校验回读）→ Confirm；落地页复查 `muse.ai/access`。表单探针中英双语，生日月份覆盖 12 个月（含 December）。
- **随机注册邮箱**：设置 `muse_mail_domain` 后每号生成随机前缀@域名；留空则直接用邮箱账号地址。
- **导出（四种格式，导出即出库）**：账号 TXT（`email|first|last|birthday|code|country`）/ 单号 JSON / 批量数组，含 `platform:"muse"` 元数据；以及 **Cookie 会话**（`format=web`，`*.session.json`：`cookies` 为 **Cookie-Editor / EditThisCookie 兼容格式**（`domain/expirationDate/hostOnly/httpOnly/name/path/sameSite/secure/session/storeId/value`）+ `cookie_header` + `user_agent` + 指纹（时区/屏幕/语言）+ 出口 IP/`mode`/`activated`/`captured_at`），供号池恢复登录态。**Cookie 只导 `muse.ai` / `.muse.ai` 域**（含 `hatch_sess`、`__Host-hatch_one_tap`、`hatch_native_auth_device`、`hatch_vml`、`datr` 等，保留 `expirationDate`）；第三方像素域（twitter/linkedin/facebook 的 `datr`/`__cf_bm` 等）不导出，`cookie_header` 也只由 muse.ai 域 cookie 拼。**直连模式下 Cookie 属 muse.ai 真域，配合同出口 IP + UA 可用于浏览器恢复会话；Shifter 模式下 Cookie 属 Shifter 域（`mode:"shifter"`），仅供留档。**
- **工作区激活 + 验收（导出的号必须已激活）**：落地 `ready`（disclosure）后点 Continue →「Setting up Muse / Preparing…」→ 自动填首次引导的名字、点 Continue/Get started 等推进按钮 → 等待工作区 VM 分配；然后用两个接口验收：`POST /api/auth/check` 必须 `200` 且 `ok:true`；`GET /api/session` 必须 `200` 且 `status:"assigned"`（含 `vm_id`）。任一不满足 → 落地记 `unactivated`、状态 `register_failed`（note 写清接口返回），不导出（`activation` 无效的号导进号池没法用）。**必须趁注册时的同一浏览器 + 同一出口 IP 完成**（换 IP 重登可能被要求 `Confirm your age`）。验收通过后才采集会话 Cookie。
- **邀请 / token（自动互邀）**：Muse 每个号有自己的邀请码（`POST /api/hatch/invite` 揭示，最多 3 次兑换，`GET /api/hatch/invite` 给 `code/invite_link/max_uses/use_count/uses_remaining/has_redeemed_invite_code`）；别人兑你的码后**双方各 +1B token（永不过期）**，须在**注册后 48h 内**在 Settings 里兑（`POST /api/hatch/invite-code/redeem`，body `{code, supportsRedemptionStatus:true}`），每号只能兑 1 次。流程：激活后先揭示并保存自己的邀请码，再自动从库里挑一个**还有名额且被兑次数最少**的号当推荐人（并发时 `invite_use_count+1` 预占、失败回滚），兑换并回读 `has_redeemed_invite_code=true` 确认；记录 `referred_by`。导出字段：`invite_code`、`invite_link`、`invite_max_uses`、`invite_use_count`、`invite_uses_left`、`invite_redeemed`、`referred_by`。默认「环式/均匀」铺开（每个号都当一次推荐人且自己兑一次）；也可用集中式（少数号吃满 3 个名额 → 单号最多 4B）。
- **全协议模式（`muse_proto=1`，需同时开 `muse_direct=1`；设置页有开关）**：不走浏览器，用 `net/http` + 自建 cookie jar + 渠道代理直调接口，走完 `GET / → consent/status → native/restart → login-options → send-otp → 收码 → confirm-otp → register-completion → OIDC bootstrap（auth.meta.com/hatch/session/bootstrap/）→ 落地判读 → save-account/check → accept-tos → GET /?activation_view=setup → 轮询 auth/check + /api/session 验收激活 → 邀请 → 采集会话`。要过 Meta 建号风控必须同时满足：① 传输层用 **uTLS（Chrome ClientHello）+ HTTP/2**（Go 默认 TLS/HTTP1.1 会被 `register-completion` 一律 403 `registrationBlocked`）；② 浏览器 fetch 头全带（`Origin`、`sec-fetch-*`、`sec-ch-*`、`X-Hatch-CSRF-Token`/`Waterfall-Id`/`Caa-Reg-Entry-Point`）；③ 模拟真人节奏（随机停顿，`confirm-otp`→`register-completion` 10~14s 等）；④ 补 `wd/dpr/theme` 与 **`_fbp`**（像素脚本写的，浏览器 confirm-otp 起就带着）cookie，并按抓包结构上报 `/api/auth/caa-events` 客户端漏斗事件（contactpoint_*、confirmation_flow_state、registration_flow_state(create_attempt/create_success)、login_success 等）；⑤ 建号后走 OIDC bootstrap 建立 Meta 会话（否则 `auth/check` 200 但 `/api/session` 一直 `none`，工作区 VM 不分配）。`register-completion` 403 `registrationBlocked` 即风控拒。**老号重登/补激活也已支持**（失败记录过冷却被重试时）：`confirm-otp` 返回 `account_selection_required` → 取 `accounts[0].account_id` 调 `POST /api/auth/native/select-account`（返回 `auth_meta_session`）→ OIDC bootstrap；`send-otp` 返回 `has_muse_account=true` 且 `confirm-otp` 直接带 `auth_meta_session` → 直接 OIDC bootstrap；已激活账号重登后落在应用根路径 `https://muse.ai/` 也判 ready → 继续激活验收/邀请（`accept-tos` 403 忽略）。**被 Meta 挂起的号**：`accept-tos` 返回 403 `checkpointRequired`（响应带 `checkpoint_url`，需在网页人工完成安全验证）或落地/激活中出现 `Confirm you're human/age`（challenge）→ 立刻按失败记录（checkpoint/challenge 类），不再空等激活；这两类 note 属终态，**不再参与失败重试**（`claimTargets`/`hasCoolingFailure` 排除）。
- **等候名单（waitlist）处理**：落地在等候名单时**不点「Join waitlist」**——用 Shifter 点「结束会话」换出口，重开 `/access` 再判：先同国换 2 次，仍等候就依次换别的国家出口（jp/tw/uk/us/sg/kr/hk）；换出口后若回到登录页，用同一邮箱重新收码登录（取码 `since` 会往后推，不复用旧码），遇到「Continue with your Meta Account」选择页点 Continue 用已有账号。全部换完仍等候才记 `waitlist`。台湾区因此恢复可注册（`museBlockedCountries` 目前为空）。
- **Continue 页处理**：「Continue with your Meta Account」选择页（已有 Meta 账号时出现）自动点 Continue 用已有账号；「Get started with Muse」（`access/disclosure`）页也自动点 Continue 进入 Muse，并把后续 onboarding（起名、连接服务等）页面记进日志；不点授权/连接类按钮。
- **老邮箱重跑**：验证码后若先出「Continue with your Meta Account」（资料等待阶段也处理）→ 自动点 Continue；点完 Meta 的 OIDC 错误页（`auth.meta.com` "Sorry, something went wrong"）在直连模式下点页面上的 Go Back 返回；若因此直接到落地页（disclosure/waitlist/年龄验证/登录页）就跳过资料页交给落地判定。验证码页红字 `We couldn't complete that request` / `We couldn't complete your login` / `Check what you entered and try again` 都会立刻触发原地重试 Confirm（不再空等 120s）。
- **风控熔断**：连续 2 个账号被硬拒时只停掉「补新任务」（`endTopUp`），不再 `StopAll` 掐断并发中的其它任务（避免半成品被误报成超时）。
- **Muse 年龄验证（2026-12 起）**：账号创建后，Muse 还要求年龄确认（`muse.ai/access/verification`，18+：视频自拍 / 上传证件 / 信用卡 $1 预授权 / 关联 Instagram 或 Facebook）。**实测日本出口（Shifter JP，固网 ISP 如 OPTAGE/IIJ/Sony）注册后直接到 `access/disclosure`，不触发年龄验证**；US/KR 实测都停在 `Confirm your age`。`Confirm your age` 统一按 `challenge` 记录。
- **Shifter 出口质量筛选**：Shifter 出口池混有 Cloudflare/Datacamp 机房与移动运营商（NTT DOCOMO/T-Mobile 等），实测这类出口基本必被拒；命中 `shifterEgressRisk` 时在提交邮箱前就点「结束会话」换出口（≤2 次），不浪费邮箱。Google Fiber 是住宅宽带，不算机房。
- **设置项**：`muse_mail_domain`、`muse_country`、`muse_bitbrowser_api`、`muse_headless`、`muse_direct`、`muse_max_concurrency`（设置页已能正常加载/保存这几项）。Muse 渠道代理在「渠道代理 → Muse」配置（API 或列表模式，粘性会话至少 9 分钟）。无测活（无会话凭据可验）。
---

## ⚙️ 使用指南

### 第一步：导入邮箱

进入「邮箱管理」，支持两种方式导入：

- **手动添加**：填写邮箱地址、密码、服务商
- **批量导入**：点击「批量导入邮箱」，每行一条，格式：
  ```
  email----password----provider
  ```
  `provider` 支持 `outlook` / `hotmail` / `gmail` 等

> Outlook 邮箱需额外填写 `client_id` 和 `refresh_token`。系统优先按 Microsoft Graph `.default` 刷新令牌；旧式令牌不接受该 scope（`AADSTS90023`）时自动按原授权刷新，并通过 Outlook IMAP XOAUTH2 收件，无需手动选择协议。

---

### 第二步：配置系统设置

进入「系统设置」，配置以下参数后保存：

| 参数 | 说明 | 建议值 |
|------|------|--------|
| 并发数 | 同时注册的账号数量，GPT 按这个数字执行 | 4～6 |
| 裂变数量 | 每个邮箱注册的子号数 | 5（即 1母 + 5子 = 6个账号）；`+别名` 子号与母号天然可被关联，追求存活率时建议调低甚至设为 0 |
| 注册错峰间隔 | 相邻两个 GPT 任务实际启动的最小间隔 | 45 秒 |
| 渠道代理 | GPT / Grok / Adobe / Leonardo / Lovart 各自配置开关和提取 API | 低并发建议 `count=1` 或小批量；API 使用粘性会话 |

在「渠道代理」选择渠道，填写完整提取 API，点击「提取并测试」，然后保存此渠道。测试使用当前草稿，不会自动保存或启用。开关关闭时新任务直连；开启后提取失败会明确报错，不会自动直连。已运行任务沿用已分配的会话，保存配置仅清理该渠道尚未分配的缓存。

BestGo 示例按钮会填入该渠道的示例 URL。`region` 控制地区，`count` 控制提取数量，`sessTime` 是出口轮换分钟数；GPT 按 8 分钟、其余渠道按 5 分钟流程预算检查，并额外预留 30 秒。缓存仅保留 30 秒；API 返回的 session、地区及其他认证参数原样保留，API 会话只分配一次。轮换计时暂按提取请求发出时保守估算，供应商的实际起算规则需以实测为准。

旧全局列表首次启动时会复制到四个渠道，来源显示为「独立列表（兼容旧配置）」，迁移后不会覆盖独立配置。切换为 API 后只使用该渠道的提取结果，旧全局设置仅作历史配置保留。API 提示 IP 白名单失败时，需在供应商后台放行运行服务的服务器出口 IP。

**代理格式：**
```
http://user:pass@ip:port
socks5://user:pass@ip:port
http://ip:port
```

---

### 第三步：启动批量生产

1. 进入「仪表盘」，点击右上角「**空跑**」按钮先测试环境
2. 点击「**生产**」，输入目标账号数量
3. 系统自动调度：优先注册母号 → 母号成功后裂变子号 → 失败自动补单直到达标
4. 实时查看成功数 / 失败数 / 进度条

---

### 查看注册详情

- 进入「GPT 注册」点击任意账号可查看**实时执行日志**（步骤级别，精确到秒）
- 点击「截图」可查看注册过程中的**浏览器截图**，方便排查失败原因
- 支持按状态筛选：待注册 / 注册中 / 已注册 / 注册失败
- 支持导出 ChatGPT 网页 Cookie 会话、Sub2API 聚合 JSON，或 CLIProxyAPI（CPA）auth-dir 格式。导出直接使用库存里的 access token 和网页 Cookie，不在下载时刷新或探针。已撤销、需重新登录、JWT 已过期的号不进文件

---

## ❓ 常见问题

**Q：浏览器第一次启动很慢？**
> A：首次运行会自动下载 Chromium（约 150MB），下载完成后后续启动秒开。

**Q：注册失败怎么办？**
> A：系统会自动重试补单，无需手动干预。查看执行日志可定位具体失败原因（如验证码超时、IP 被封等）。

**Q：不配置代理可以用吗？**
> A：可以，在「渠道代理」关闭对应渠道的开关即可直连。开启代理后必须配置有效来源；空列表或 API 失败会报错。

**Q：能不能完全不开浏览器做纯协议注册？**
> A：主流程始终是 HTTP 客户端。Sentinel 不再本地拼接，也不再启动 Chromium：用 Node 假 Windows Chrome 146 环境执行官方 SDK，网络回调到同一条 TLS。无法取得真实 token 时注册失败，不会用伪 token 降级。

**Q：注册成功的号几分钟后就 401 `token_revoked`，网页 Cookie 却还能换出 session？**
> A：这是注册时上报的浏览器画像被异步风控判为“无人操作/非真实浏览器”，约 6~16 分钟后整张 AT 被撤（`me` / `accounts/check` / `conversation/init` 同时 401），网页会话仍会把同一张已撤 AT 再吐一遍。真实 Chrome 对照实验证明决定因素是官方 Sentinel 的 Session Observer 里有没有真实用户交互，以及 `t`（dx 环境指纹）是否完整；RUM / Cloudflare JSD / ces 遥测和登录后的页面心跳都不是必需项。当前版本已在假浏览器里补齐这两项，并用 `keydown` / `pointermove` 数量与 `t` 长度做失败即关闭校验。若日志出现 `sentinel_so_empty` / `sentinel_t_error`，说明官方 SDK 改版后假环境又缺了 API，用 `scripts/lab/lab_driver.js` 复现并补齐。

**Q：注册出来的号一用（生图）就被封 / 还没用就死了？**
> A：封号几乎都是"关联"问题，而不是单个号的行为。请逐项对照：
> 1. **注册指纹**：协议引擎用 Chrome 146 PSK TLS/HTTP2 指纹；HTTP UA/Client Hints 与该指纹对齐；关键动作的 token 来自 Node 里执行的官方 SDK，不是本地拼接。
> 2. **测活**：旧版测活用无 Cookie 的新浏览器请求 `/backend-api/me`，会制造假 401；本版本恢复账号 Cookie、注册 UA、屏幕、时区和原粘性代理 session，并由网页自身验证 `/api/auth/session`。
> 3. **用号方式**：`auth_data` 里带有注册时的 `user_agent` / `screen` / `registered_ip` / `registered_country` / `registered_timezone` / `proxy`。下游网关应沿用同一地区和代理线路，不要用一台服务器的固定 IP 集中调用大量账号。
> 4. **裂变子号**：`a+001@…`、`a+002@…` 与母号是同一个邮箱，OpenAI 一眼就能关联；母号被封时子号大概率跟着走。看重存活率就把裂变数量调低。
> 5. **节奏**：免费号有很低的生图配额，新号第一天就高频生图会立刻触发风控；建议养号（先正常聊几轮）、分散使用时间、单号限速。

**Q：账号导出格式是什么？**
> A：在「GPT 注册」勾选账号后可选择“导出网页会话”“导出 Sub2API”或“导出 CPA”。网页会话包含可恢复到 `chatgpt.com` 的 Cookie、Cookie Header、注册 UA、屏幕、时区和代理信息；单账号为 JSON，多账号为 ZIP。导出直接写入库存凭据，不走代理。已撤销、需重新登录、JWT 已过期的号不进文件。要确认号是否还能用，用账号页的测活。

---

## ⭐ 如果觉得好用，欢迎 Star！
