<p align="center">
  <h1>Xhx2API Panel</h1>
</p>

<p align="center">
  <b>把商汤「小浣熊」登录态包成 OpenAI / Anthropic 兼容 API 的多账号网关 · 附 Web 管理面板</b><br>
  三协议入站 · 多账号轮转 · 自动续期 · 账号池轮转 · 单二进制 · 内嵌面板
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white&style=flat-square">
  <img alt="API" src="https://img.shields.io/badge/API-OpenAI%20%7C%20Anthropic-412991?style=flat-square">
  <img alt="Deploy" src="https://img.shields.io/badge/Deploy-Single_Binary%20%7C%20Docker-2496ED?style=flat-square">
  <img alt="License" src="https://img.shields.io/badge/License-MIT-green?style=flat-square">
</p>

---

> 本项目与商汤科技无任何关系，**非官方、未获授权**，仅个人自用；仓库不含任何账号、token 或密钥。

> [!IMPORTANT]
> **本仓是 [workbuddy2api-panel](https://github.com/misakano7545/workbuddy2api-panel) 的严格派生**（同一作者），只把上游适配层换成小浣熊；小浣熊协议事实**取自公开实现，并结合作者对本人账号的抓包分析印证**；基线仓仍在维护，但**不保证能力随时同步**。
>
> **维护方式披露**：本仓的 issue / PR 处置、代码审查、测试与修复实现由 **Ekko Studio + Hermes Agent**（AI 编码 agent）辅助完成，合并与发布决策由维护者本人作出。作者是学生，因家庭经济困难，周末需兼职，业余还有摄影、公交等自己的兴趣——**本项目兴趣驱动，更新随缘，不代表作者有全部精力投入维护**，也可能出现较长时间没有提交，请勿当作有 SLA 的商业项目。
>
> 风险自评：**上游随时可能收紧导致通道不可用**；因使用非官方客户端导致的账号风控 / 封禁，由使用者自行承担。

> [!WARNING]
> **郑重提醒**——这段话针对两类人：**现实中与作者同校的使用者**，以及**拿本项目搭建对外中转站、做批量小号 / 售卖额度等恶意滥用的人**。
>
> 作者无法追踪、也不会去追踪任何人的行为，不对任何人行使监控。但必须把话说清楚：上述用法**严重违背上游项目作者与维护者的初衷**，也是消耗本仓作者维护动力的最大来源——本项目免费、开源、由一名学生用课余时间维护，不是给任何人拿去转卖的资源。
>
> 如果哪一天这个项目**确确实实让作者心力憔悴、不再有动力维护，本仓也会停止维护**，且不另行通知。上游的今天，可能就是本仓的明天，请自重。
>
> 同样的底线也适用于**同校使用者**：若有人出于一己私利，或以作者无法理解、也不知情的行为，把本项目的情况反映到**学校信息中心**、作者所在的**二级学院**，乃至**学院院长与校方其他上级领导**，藉此换取奖学金等个人好处，**本仓也会同时停止维护**。这不是赌气——接受核查、说明与后续处理所占用的时间与心力，已经超出本仓能承受的维护成本。

## 项目简介

把商汤「小浣熊」（`xiaohuanxiong.com`）的 Web/桌面客户端登录态，包成**本地 OpenAI 兼容网关**，
同时提供 **Anthropic Messages** 与 **OpenAI Responses** 两个入口，让 Claude Code / Codex 这类
编码代理直接把它当模型服务用。单二进制、内嵌管理面板、多账号轮转与自动续期。

本仓是 [workbuddy2api-panel](https://github.com/misakano7545/workbuddy2api-panel) 的**严格派生**：
目录结构、面板、账号池、调度器、三协议入口全部沿用基线，只把「上游适配层」换成小浣熊：
`internal/upstream`（HTTP/SSE/目录/额度/礼包/每日积分/打卡挑战）与 `internal/auth`（IAM JWT 凭证 + 双身份 id 匹配 + 密码续期）。

- **OpenAI SDK / curl** → `POST /v1/chat/completions`
- **OpenAI Codex / 新版 Agent** → `POST /v1/responses`
- **Claude Code / Anthropic SDK** → `POST /v1/messages`（同时挂 `/messages`、`/v1/messages/count_tokens`）

## 小浣熊上游是什么形状

| 能力 | 上游 | 说明 |
|---|---|---|
| 对话 | `POST {llm_base}/chat/completions` | OpenAI 形状；SSE 是标准 `data:` 帧 |
| 续期 | `POST /api/iam/v1/auth/login/password/phone` | 登录态是 IAM JWT（`iss=xiaohuanxiong.com/iam`，固定 30 天、**无 refresh**；旧 `POST {auth_base}/refresh` 对 IAM 是空操作）。续期靠密码登录：`{nation_code, phone, password}`（phone/password 走 AES-128-CFB 密文 `senseraccoon2023`）。首次设密码用 `PUT /api/iam/v1/account/password/set`（设完旧 token 立刻失效，须马上密码登录）；已设过密码的号上游拒绝重设（401 `AUTH_CREDENTIAL_INVALID`）。**已设过密码的号改密码**用 `PUT /api/iam/v1/account/password/old` `{old_password, new_password}`（均密文，需要当前有效 token；成功即吊销当前 token，须马上用新密码密码登录） |
| 目录 | `GET {llm_base}/model_catalog` | `data.categories[].models[]`，`visible:false` 不展示 |
| 积分 | `GET {points_base}/balance` | `data.available_points` + 钱包字段；`total_chargeable_points` 是实际可扣费额度，`topup_frozen`/`enterprise_reserved`/`enterprise_topup_points` 标出不可花费部分，`owner_type`/`owner_id` 用于校验凭证是否串号 |
| 每日积分 | `GET {origin}/api/web/office/v3/setting_info` | **手动领取**：每日 300 分需用户在官网主动领（阿里云无痕验证，服务端无法自动化），领取后 7 天有效。`setting_info.daily_point_claim = {enabled,status:"claimable"|"claimed",points}` 是领取状态（面板「积分已领/可领积分」标签即来自它），面板只提供「官网领积分 ↗」入口 |
| 手机端首登 | `POST {origin}/api/web/mobile/v1/login/points/grant` | 与桌面端那笔额度独立，桌面端领过的号照样能领 |
| 任务状态 | `GET {points_base}/tasks` | 只读回任务三组：`new_user_task_states`（注册/桌面端/移动端礼包）、`invitee_task_states`（活跃 7 天/首次付费）、`invite`（邀请码与进度）。上游**没有任何「完成任务」写端点**（POST/PUT 全是 404），能靠 API 领的只有桌面端与移动端两笔礼包 |
| 验证码登录 | `POST {auth_base}/send_sms` + `POST {auth_base}/login_with_sms` | 官方网页端同款通道：`phone` 必须是密文（AES-128-CFB，密钥 `senseraccoon2023` 就写在网页里，见 `upstream.EncryptSmsField`），明文回 `params_encryted_error`；`sms_code` 明文。登录不需要图形验证码，发码则可能要阿里云滑块回执 |
| 换码登录 | `POST {auth_base}/login_with_authorization_code` | 用 `office-raccoon://` 回调里的 code 换票 |
| 打卡挑战 | `{community_base}` `api/web/community/v1` | 21 天挑战（`2026-winter`）：登记 turn → 发 chat（带 `X-RACCOON-Session-ID`/`X-RACCOON-Turn-ID`）→ 轮询打卡结果；详见下文「21 天打卡挑战」 |

**两套身份 id**（2026-12-20 起）：同一个人在小浣熊有两套 id——导出 JSON 里的平台 UUID（`pu-…`，也是 IAM JWT 的 `sub`）
与 `/user_info` 返回的旧数字 uid（`data.id`，如 `8741899`）；`/user_info` 的 `data.uuid` 是另一套 `u-…` 值，**不是** `pu-…`。
账号身份比较一律走 `auth.Auth.SameAccount`（本地 uid + 档案 `platform_user_id` × 上游 id + JWT `sub`，任一相同即同一人），
`LoginWithPassword` 会把新票 JWT 的 `sub` 带进 `fresh.PlatformUserID`。

网关只做四件事：选号与续期、把响应帧里的 `model` 改回客户端请求的名字、
把「请求本身被拒」与「账号故障」分开、把 chat 的 SSE 翻译成 Anthropic / Responses 的线上形状。
出站聊天请求体除 `model` 外**原样透传**（多模态、`tool_choice`、`parallel_tool_calls` 都跟着走）。

## 优先消耗账号（手动标记）

在账号列表操作栏点「优先」可把某账号标成**优先消耗**（再次点击「取消优先」取消）。优先组生效时：
压过每日积分优先 / 快过期优先 / 积分权重 / 闲置补偿 / 会话粘性，新请求全部打到优先组；
优先组只有禁用 / 冷却 / 在途满 / 本轮已重试过的号时，自动回落普通选号策略。
标记持久化在 `data/state.json`（`preferred: true`），重启不丢；状态列显示「优先消耗」标签，筛选下拉也有「优先消耗」项，页头显示当前优先数量。
接口：`POST /panel/api/accounts/{uid}/prefer`、`POST .../unprefer`、`GET /panel/api/preferred`。

## 快速开始

```bash
git clone https://github.com/jornlin/xiaohuanxiong2api-panel
cd xiaohuanxiong2api-panel
cp config.example.json config.json     # 按需改 listen / api_key
go build -o xhx2api ./cmd/server
./xhx2api -config ./config.json
```

```bash
curl -s http://127.0.0.1:7867/healthz
curl -s -H 'Authorization: Bearer <api_key>' http://127.0.0.1:7867/v1/models
curl -s -H 'Authorization: Bearer <api_key>' -H 'Content-Type: application/json' \
  -d '{"model":"raccoon-090dd3","messages":[{"role":"user","content":"你好"}]}' \
  http://127.0.0.1:7867/v1/chat/completions
```

面板：`http://127.0.0.1:7867/panel/`，输入 `api_key` 进入（与 `/v1` 同一把钥匙）。
Docker：`docker compose up -d --build`（`auths/`、`data/`、`config.json` 都挂出来）。
个人服务端一键部署（本地测试 → 确认已推送 → ssh 拉取重建 → 健康检查）：`scripts/deploy_server.sh`（`--help` 看选项）。

## 加账号

「添加账号」弹窗有五个入口：**微信扫码** / **手机验证码** / **授权页登录** / **refreshToken** / **JSON 导入**；工具栏的「导入凭证」按钮也仍可用。

**JSON 导入**：把客户端导出的账号 JSON 整份原样落盘并入池，不用再逐个补资料。

- 入口：「添加账号 → JSON 导入」可多选 `.json` 文件或直接粘贴；接口 `POST /panel/api/accounts/json-import`，
  接受单对象 / JSON 数组 / `{"accounts":[…]}` / 换行分隔多份。
- 采信导出里已有的 uid / 昵称 / 手机号 / 邀请归因 / 积分快照（零上游请求）。
- 落盘内容：常规 token / 密码 / 设备 ID 之外，还保存导出档案字段——注册与登录时间、`session_id`、
  office 身份、邀请码、邀请人手机号、被邀请人记录、积分快照（available/reward/topup/…）、`owner_id`、
  礼包到期与终态（desktop/mobile granted）、`model_health`、`expected_points`、`export_source`，
  以及 **`export_raw` 整份原始导出**（无损兜底）。
- 同批导出的 `phone → invite_code` 映射会把 `invited_by`（手机号）翻成邀请码；盘中已有更晚到期凭证时跳过不覆盖；
  导入的账号不走入池自动设密码 / 自动领礼包（保留导出里的密码与礼包终态），积分快照直接写入池状态。
- 导出 uid 是平台 id（`pu-…`）而非数字 office uid：余额归属校验按导出档案里的 `owner_id` 判同源；
  身份比对走 `auth.Auth.SameAccount`（见「两套身份 id」），不会再把同一个人误判为「密码不一致」。

**导入凭证**（面板「导入凭证」）接受三种粘贴：

1. 账号 JSON：`{"access_token":"eyJ…","refresh_token":"eyJ…","nickname":"小浣熊-1"}`
2. 只有 access_token：直接粘 `eyJ…`（能用，但过期后无法自动续期）
3. 授权回调链接：`office-raccoon://auth/callback?code=…&state=…`

第 3 种来自浏览器：登录 `xiaohuanxiong.com` → 打开 `{origin}/code/authorize?login_source=desktop` →
浏览器跳到 `office-raccoon://auth/callback?...`（提示打不开是正常的）→ 复制整条链接。

账号文件落在 `auths/<uid>.json`（0600，原子写），含 `password` 字段（IAM 登录密码，用于自动续期）。
入池（saveAccount）后异步调用 `ClaimNewcomerNow` 领一次性新手礼包：桌面端 + 移动端各 3000 分，
加注册礼包 3000 分合计 **9000**（注册礼包由上游注册时服务端发）。

**入池自动设密码**：所有入池路径（扫码/短信/授权回调/导入凭证/重登）都走 `saveAccount`，入池后自动给还没有保存密码的账号设随机密码并保存：

1. 生成随机密码 `Xhx-<8hex>-Aa9`（满足上游密码策略）
2. `PUT /api/iam/v1/account/password/set`（设完旧 token 立刻失效）
3. 紧接着 `POST /api/iam/v1/auth/login/password/phone` 密码登录换一张新的 30 天 IAM token
4. 密码 + 新票写回 `auths/<uid>.json`（0600，明文 `password` 字段）

边界：账号之前**已经设过密码**（上游 `password_status=set`）时上游拒绝重设 → 不改密码、只记日志，
面板「密码」列显示未设置（一键设置会提示上游已设过密码），用 ⋯ 菜单「填写密码」输入原密码补齐；token 已过期/缺手机号的号跳过。
重新登录同 uid 时 `saveAccount` 先继承旧凭证里的 `password/password_pending/phone/device_id/invited_by`。
调度器 `runPasswordRenewLoop` 每小时兜底扫一遍：没保存密码且 token 仍有效的号自动补设（与入池同一条链路）。

**半自动登录脚本**：`scripts/xhx_login_flow.py`（只用标准库）把「发起授权 → 浏览器登录 →
提交回调 → 入池 → 核对新手任务」串成一条命令，浏览器里那几步（过验证、收验证码、
点确认授权）仍由人完成。重复提交/链接失效这类幂等场景它按「先看账号池」处理。

**邀请关系只能绑在注册那一刻**：上游**没有"补绑"接口**（10 条候选路由实测全 404，对照 `/points/v1/tasks` 返回 401）；
邀请码只出现在**注册/登录请求的归因载荷**里（`registration_attribution{invite_code,registration_entry,registration_source}`）。
所以 `/panel/api/login/sms` 支持可选的 `invite_code`：未注册的号在"登录即注册"时带上它；已注册的号带也无效。

**添加账号 → 手机验证码（人工只做"发码"这一步的闭环）**：

1. 面板给出**邀请码下拉**（池里各账号的邀请码，随机预选一个；`GET /panel/api/invites` 提供数据）与一条可复制的注册链接
   `https://xiaohuanxiong.com/register?lang=zh&invite_code=<码>`
2. 复制链接 → 浏览器打开 → 填手机号 → 点「发送验证码」（人工过验证）
3. 回面板填**手机号 + 验证码** → `POST /panel/api/login/sms`（带 `invite_code`）完成注册登录
4. 账号自动落盘入池；邀请码随注册归因上报，面板刷新邀请进度

两条上游端点的验证码要求不同：`send_sms` 要阿里云滑块回执（`captcha_verify_error`，面板内网地址多数会被拒，面板如实报上游原话）；
`login_with_sms` **不需要图形验证码**。标准流程是用注册链接在**自己的浏览器**里发码（人工过验证）→ 回面板填手机号+验证码登录。

## 配置

`config.json` 的每个键都能用 `Q2A_<大写>` 环境变量覆盖（环境变量优先）。

| 键 | 默认 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:7867` | 监听地址（容器部署要 `:7867`） |
| `api_key` | `""` | `/v1/*` 与面板的密钥；空 = 不鉴权（仅本机） |
| `auth_dir` / `state_file` | `./auths` / `./data/state.json` | 账号目录与池状态 |
| `default_model` | `raccoon-090dd3` | 请求缺 model（或写 `auto`）时使用；须为上游目录中存在的模型名 |
| `upstream.llm_base` / `auth_base` | 内置常量 | 推理网关 / 鉴权基址 |
| `upstream.points_base` / `origin` / `community_base` | 内置常量 | 积分 / 主站（手机端首登奖励）/ 社区活动域（打卡挑战） |
| `upstream.timeout_seconds` / `header_timeout_seconds` / `idle_timeout_seconds` | `120/120/300` | 短请求总超时 / 首字节超时 / 流内空闲 |
| `upstream.user_agent` / `client_version` | 内置 | 出站 UA / `x-client-version` 指纹头（默认对齐官方桌面端 `v1.3.7`，自动带 `X-Request-Id` / `x-client-os-version`；**不发 `X-Client-Device-ID`**：本地 device_id 与上游绑定值不一致会被判 device_session_mismatch → 403 200114） |
| `proxy.*` | 见示例 | 短效代理池（按需弹性），见下文「代理池」。快速说明：`enabled`、`provider`（`kuaidaili`）、`secret_id`/`secret_key`、可选 `order_id`/`username`/`password`（留空自动 `getproxyauthorization`）、`direct_max_concurrency`（默认 10，低峰直连阈值）、`ip_capacity_concurrency`（默认 15，单 IP 共享槽位，不绑定账号）、`max_ips`、`ttl_seconds`、`check_interval_seconds`、`probe_url`（空=内置模型目录探测）、`fallback_direct`（无可用槽位回退直连；false 返回 503） |
| `cooldown.plan_credit` / `soft_rate` / `soft_rate_max` | `12h/10s/60s` | 额度、限流冷却与退避封顶（429 由全局闸门限速，账号冷却只做短隔离） |
| `retry.max_rotate` / `busy_rotate` | `3` / `6` | 换号重试预算：普通错误（400/422/业务）最多尝试账号数；上游繁忙/5xx/额度/凭证失效额外换号次数 |
| `retry.delay_ms` / `max_delay_ms` | `250` / `2000` | 换号前短退避基数与单次上限（指数增长 + ±50% 抖动） |
| `pool.*` | 见示例 | 在途上限 `max_in_flight`、熔断/降权阈值与冷却、闲置补偿权重、`prefer_daily_quota` / `daily_tail_points`（每日额度优先）、`expiring_soon`、`max_tokens_per_min`（单账号每分钟 token 预算，默认 `150000`，0 = 关闭；超预算的号暂时退场、全池超预算软回退） |
| `session_sticky.enabled` / `ttl` / `gc_interval` | `true` / `30m` / `5m` | 同一会话粘同一账号（上游 prompt 缓存命中） |
| `prompt.mode` / `file` | `passthrough` | 提示词模式（默认原样透传） |
| `logging.*` | 见示例 | 调用来源记录；请求归档 `request_archive_enabled` / `_dir` / `_retention_days` / `_max_mb`（改动归档段需重启） |
| `schedule.keepalive_hours` | `[3]` | token 保活时点（本地小时，0–23） |
| `schedule.keepalive_enabled` | `true` | 保活定时任务开关 |
| `schedule.balance_refresh_enabled` | `true` | 周期刷新余额（不刷 token、**不解除**熔断/冷却） |
| `schedule.balance_refresh_minutes` | `5` | 刷新周期（分钟）。上一轮**结束**后开始计时 |
| `schedule.balance_refresh.concurrency` | `1` | 同时在途的账号数，上限 8。`1` = 严格串行（最稳） |
| `schedule.balance_refresh.gap_min_seconds` / `gap_max_seconds` | `1` / `2` | 号间随机间隔区间（秒，可带小数） |

**刷新节奏是一条通道**：周期刷新与面板「刷新积分」共用上面这份节奏并互相避让，同一时刻只会有一条链路打余额接口。
改动 `schedule.*` 全部热生效（保存后周期刷新从现在重新计时）。

## 每日积分（手动领取）

上游每日 300 分是**手动领取 + 阿里云验证**，领取后 7 天有效。阿里云验证参数与真实交互会话绑定，服务端无法生成 `captcha_param`。
面板账号行显示「积分已领 / 可领积分」标签（来自 `setting_info.daily_point_claim`）；点工具栏「官网领积分 ↗」去官网手动领。
离线做法：把凭证注入官方客户端、用 CDP 真实鼠标轨迹点击「领取积分」（一账号一设备 ID）。

## IAM token 续期与密码管理

上游登录态是 IAM JWT（30 天固定有效期、**无 refresh**）。续期靠 **IAM 密码登录**：

- 首次设密码：`PUT /api/iam/v1/account/password/set`（需当前有效 token；**设完旧 token 立刻失效**，须马上密码登录）
- 改密码（已设过密码）：`PUT /api/iam/v1/account/password/old` `{old_password, new_password}`（均 AES-128-CFB 密文，需当前有效 token；**成功即吊销当前 token**，须马上用新密码密码登录）；上游要求短信/微信验证时返回 VERIFICATION 码，面板无法自动过
- 密码登录：`POST /api/iam/v1/auth/login/password/phone` `{nation_code, phone, password}` → 新 30 天 token（无需短信/滑块）
- 已设过密码的号再调 `/password/set` 会被拒（401 `AUTH_CREDENTIAL_INVALID`）→ 用面板「填写密码」输入原密码（先密码登录校验有效性），或对已保存密码的号用「改密码」
- **改密中间态**：改密成功但紧接着的新密码登录失败时，新密码以 `password_pending` 落盘（旧 token 已被上游吊销、旧密码作废）；后续单号/批量续期、再次改密、调度器与请求前预刷新都会优先用 pending 密码恢复，换票成功后晋升为正式 `password` 并清空 pending

面板：

- 账号表「密码」列（可排序，默认已设在前）：已保存 → `••••••` + 眼睛（`GET /panel/api/accounts/{uid}/password` 按需取明文）；
  未保存 → 一键设置（`POST /panel/api/accounts/{uid}/auto-password` 生成随机密码并续期）；
  密码登录返回了不同账号 → `⚠ 密码不一致` 红标 + ✎ 重新填写（`POST /panel/api/accounts/{uid}/password` 校验并保存）
- 「设密码续期」`POST .../set-password`；「密码续期」`POST .../renew-password`（用已保存密码续期）
- 「改密码」`POST .../change-password`（已保存密码的号：用旧密码改新随机密码并立即续期，返回新密码；没保存密码的号 409）
- 「全池密码续期」`POST /panel/api/accounts/renew-all`（后台进度任务 kind=renew：有密码的续期；无密码且 token 有效的设密码续期；其余列 manual）
- 「批量改密码」`POST /panel/api/accounts/change-all-passwords`（后台进度任务 kind=change：已保存密码的号用旧密码改成新随机密码并立即续期；未保存密码/缺手机号/已过期/旧密码失效/需验证码的号列 manual 等人工处理）
- 「自动设密码」`POST .../auto-password`（单号幂等）
- 调度器 `runPasswordRenewLoop`：启动即扫 + 每小时扫——已保存密码且 token 剩余 <7 天的号自动密码登录续期；没保存密码且 token 仍有效的号自动设密码（`RunAutoPasswordInit` 兜底）
- 请求前预刷新（`handler.renewTokenIfNeeded`）也走密码登录，身份比对同样走 `SameAccount`
- 密码续期的「需人工」名单在进度条下方可展开（逐号 uid + 原因）；密码登录返回不同账号时旧凭证不覆盖，并在账号文件记 `password_mismatch`，列表红标、可筛选，重新填写成功后自动清除

**为什么导入的 `pu-…` 账号曾经续期失败**：导出 JSON 的 uid 是平台 UUID（`pu-…`，IAM JWT 的 `sub`），
而密码登录后 `/user_info` 返回的 `data.id` 是旧数字 uid（如 `8741899`），`data.uuid` 又是另一套 `u-…`；
只比单个字段会把同一个人误判成「不同账号」。修复后 `SameAccount` 交叉匹配两套 id，真串号（两边都对不上）仍拦截。

## 批量任务进度条

所有逐号打上游的「全部/批量」操作都是**后台任务 + 实时进度条**：

| 按钮 | 端点 | 进度 kind | 号间间隔 |
|---|---|---|---|
| 刷新积分 | `POST /panel/api/balance`（独立进度条 `/balance/status`） | — | 按配置 `schedule.balance_refresh` |
| 全部保活 | `POST /panel/api/keepalive` | `keepalive` | 0.2s |
| 全池密码续期 | `POST /panel/api/accounts/renew-all` | `renew` | 150ms |
| 批量改密码 | `POST /panel/api/accounts/change-all-passwords` | `change` | 150ms |
| 补全手机号 | `POST /panel/api/profiles/sync` | `profiles` | 1.5s |
| 批量测活 | `POST /panel/api/accounts/probe` | `probe` | 1.5~2.5s |
| 复测禁用 | `POST /panel/api/accounts/probe`（`{"include_disabled":true}`） | `rescue` | 1.5~2.5s |
| 设备体检 | `POST /panel/api/accounts/device-audit` | `deviceaudit` | 0.3s |
| 新手任务 | `GET /panel/api/tasks` | `tasks` | 0.25~0.45s |
| 领新手礼包 | `POST /panel/api/grants` | `grants` | 3~6s |
| 打卡挑战批量 / 批量兑换 | `POST /panel/api/challenge/task/start` 等（独立进度条） | — | 3~6s / 1.5~3s |

- 启动接口立即返回 `{"ok":true,"job":{...}}`（同 kind 已在跑时返回当前快照，不排队不翻倍）；
- `GET /panel/api/progress` 返回全部 kind 的进度快照，`POST /panel/api/progress/{kind}/stop` 中止（当前号跑完即停）；
- `GET /panel/api/overview` 也带一份 `batch_jobs` 摘要（不含逐号 `results`）；
- 前端账号表上方 `#batchBars` 每任务一条进度条（1 秒轮询，刷新/切页自动接管）；快照只在内存。

## 一账号一设备 ID（不可妥协）

上游按**设备**绑定活跃会话：同一个 `clientDeviceId` 同时只能有一个账号在线。用同一设备切号，前一个账号会被顶下线
（`session dead`，连 `refresh_token` 也 401，**不可恢复**）。所以每个账号必须有**自己专属、永久固定**的设备 ID，
落在 `auths/{uid}.json` 的 `device_id`：

| 端点 | 作用 |
|---|---|
| `GET /panel/api/accounts/{uid}/device` | 取设备 ID，缺失则生成 UUID4 并落盘 |
| `POST /panel/api/accounts/{uid}/device` | 回写（幂等；**拒绝覆盖已绑定的不同 ID**） |
| `POST /panel/api/accounts/{uid}/device/rotate` | 手动更换：生成全新 UUID4 并落盘（面板「换设备ID」直接生效） |

日常对话请求路径不受此约束（网关不切换设备身份），只有「把凭证装进官方客户端」才需要遵守。

**设备异常（`device_untrusted`）**：`user_info` 返回 `trusted_device.device_bind_state=suspicious`（`device_session_mismatch`）
表示会话被绑定到了另一台设备（bind/heartbeat 恒 400 无自愈通道）。**仅作面板提示，不影响 LLM 请求与选号**：
实测 2026-12-27 的 15 个 suspicious 账号（不带 `X-Client-Device-ID`，与网关出站一致）中 8 个正常 200、
5 个 200114、2 个 200109——失败来自账号自身风控状态，不是设备标记。面板状态列仍标「设备异常」；
网页端重新登录并重新导入凭证后点「设备体检」可刷新/清除标记（`bound`/`unbound` 清除）。

## 21 天打卡挑战（2026-winter）

上游「百业千企 AI 实战季」的日常挑战线：每天完成当日案例 → 有效打卡 1 次 → +1 次转盘抽奖；
累计 3 / 7 / 14 / 21 天各有一档阶段奖励（不要求连续）。**纯 HTTP 可完成**（不需要桌面客户端）：

1. `POST /api/web/office/v3/activity_cases/local_turns` body `{activity_code:"2026-winter", session_id, turn_id}`（任意 UUID）
2. `POST /api/web/llm/v2/chat/completions`，头 `X-RACCOON-Session-ID: <session_id 明文>` + `X-RACCOON-Turn-ID: <turn_id>`，body 发今日案例 prompt
3. 轮询 `POST .../local_turns/status` → `checkin.status = first_success`；日历当日变 `checked_auto`，`me/assets` 的 `draw_count +1`

坑：`X-RACCOON-Session-ID` 必须用**明文** session_id（`acp-v1-<base64>` 形式会一直 pending）；
`ineligible` 是 turn 级状态（登记后、未被判定为有效打卡时都会是它，不是账号资格门槛；服务端遇它会再轮询约 5 秒确认，批量打卡里计为「跳过」）；
未同意规则（`winter/consent`）时同样返回 `ineligible`（服务端打卡会自动同意，每号一次永久有效）；近期触发 200109 风控的号会立刻 429。

### 面板接口

| 端点 | 作用 |
|---|---|
| `GET /panel/api/challenge` | 全池概览（3 分钟缓存；`?force=1` 强制刷新） |
| `GET /panel/api/accounts/{uid}/challenge` | 单号明细（日历/资产/阶段奖励/抽奖记录/邀请） |
| `POST /panel/api/accounts/{uid}/challenge/checkin` | 服务端完成今日打卡 |
| `POST /panel/api/accounts/{uid}/challenge/consent` | 同意活动规则（打卡时自动同意，一般无需单独调） |
| `POST /panel/api/accounts/{uid}/challenge/draw` | 抽奖 1 次 |
| `POST /panel/api/accounts/{uid}/challenge/claim-rewards` | 领阶段奖励（body `{reward_id}` 可选） |
| `POST /panel/api/accounts/{uid}/challenge/makeup` | 补卡（body `{target_date}`） |
| `GET /panel/api/accounts/{uid}/challenge/records` | 抽奖记录 / 奖励单 / 坚果流水 |
| `GET /panel/api/challenge/rewards` | 全池奖励汇总（3 分钟缓存，`?force=1` 强制刷新） |
| `GET /panel/api/challenge/shop` | 兑换商店快照（3 分钟缓存，`?force=1` 强制刷新） |
| `POST /panel/api/accounts/{uid}/challenge/shop/exchange` | 单号兑换（body `{item_code, quantity}`，`request_id` 幂等） |
| `POST /panel/api/challenge/shop/task/start` | 批量兑换（body `{item_code, quantity, uids?}`，串行） |
| `POST /panel/api/challenge/task/start` | 批量任务（body `{action:"checkin"\|"draw"}`） |
| `GET /panel/api/challenge/task/status` | 批量任务进度 |
| `POST /panel/api/challenge/task/stop` | 中止批量任务 |

批量任务：服务端串行 + 频次限制（打卡号间随机 3~6 秒、抽奖 1.5~3 秒；失败号记入重试队列），
按概览快照预筛候选（只跑今日未打卡 / 有抽奖次数的号）；瞬时失败（503/超时）自动重试 1 次；
429/200109 风控号冷却 3 小时；候选排序：冷却中的风控号排最后，其余按累计打卡天数升序；`ineligible` 计「跳过」不进重试队列。

面板「打卡挑战」页：二级页签「账号列表 / 奖励汇总 / 兑换商店」，列表默认读本地缓存（`localStorage`，跨天作废），点「刷新」才强制同步上游。
「奖励汇总」为全池抽奖 + 阶段奖励台账（奖品聚合卡、来源与类型筛选、搜索、兑换码一键复制、明细含过期时间与物流单号）。
「兑换商店」= 坚果兑换商品（商品卡 + 选账号弹窗 + 批量进度条；兑换真扣坚果不可撤销，数量受 `per_user_limit` 约束）。

## 代理池（短效代理）

只接管 **LLM 对话与生图** 出站请求；token 刷新、续期、签到、余额、打卡等账号维护请求始终直连。
默认 `proxy.enabled=false`（全部直连），在面板「代理池」页右上角「代理设置」启用并填写快代理凭据，保存后热生效。

**共享并发槽位池**：每个 IP 默认 15 个并发槽位（`ip_capacity_concurrency`），按请求动态 `Acquire/Release`，
不绑定账号；并发超过直连容量（`direct_max_concurrency`，默认 10）才按需拉取新 IP，上限 `max_ips`。
有活跃 IP 且有空槽时优先走代理，避免暴露本机出口；无可用槽位时按 `fallback_direct` 回退直连或返回 503。
日间有效 IP 选择：健康优先 → 上次同账号使用的 IP（软亲和，不占槽）→ 槽位负载最低 → LRU。
剩余有效期优先取快代理 `getdpsvalidtime`，每 5 分钟刷新，失败回落 TTL。

**生命周期**（请求失败、200109/200114 风控、单次验活失败都不释放 IP）：

- 到期先实际验活（`ProbeURL`，空则内置模型目录）：仍可用延长 5 分钟，确认不可用才 `expired`；
- 主动验活连续 2 次失败（自测确认不可用）或人工释放 → `released`；
- 请求传输层错误（Proxy Failed / 407 / EOF / 超时 / 连接失败）触发该 IP 定向实测，确认不可用才释放；
- **失败熔断**：2 分钟窗口内传输层失败 ≥2 次、连续失败 ≥3 次或失败率 ≥30%（≥6 样本）→ 临时隔离 2 分钟
  （不释放，隔离期不分配，到期自动回候选并重新探测，验活通过解除隔离）；隔离/不健康 IP 不计入可用容量，
  `ensureCapacity` 会补拉备用 IP；
- 每出口超时：首字节 30s、建连 8s、非流式总超时 45s（坏代理由此快速暴露，不挂死槽位）。

**面板**：「代理池」页运行态（活跃 IP 表：代理地址 / 状态 / 自测或隔离状态 / 槽位占用 / 剩余有效期来源 /
请求·成功·失败·风控·Tokens / 最近账号 / 释放；KPI：活跃 IP、当前并发与槽位、累计获取/余额、请求/失败与风控；
隔离数量；生命周期事件表），「代理设置」弹层（关闭后不占主页面）；「刷新余额」即时查询订单剩余去重量/提取量
（`getipbalance` 的 `balance`/`fetch_balance`），后台约每分钟自动刷新。
接口：`GET /panel/api/proxy/status`、`GET /panel/api/proxy/events`、`POST /panel/api/proxy/balance`、`POST /panel/api/proxy/release`。
事件日志 `data/proxy-events.jsonl` 记录 `acquire/isolate/unisolate/recover/unhealthy/release/expire/extend` 及
`reason`/`healthy`/`isolated`/`recent_fail` 字段；请求记录带 `proxied`/`proxy`（面板「线路 / 代理」列，支持 `proxied=yes|no` 筛选）。

## 接入客户端

**Claude Code**

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:7867
export ANTHROPIC_AUTH_TOKEN=<api_key>
```

**Codex**

```toml
model_provider = "xhx"
model = "raccoon-090dd3"

[model_providers.xhx]
name = "小浣熊"
base_url = "http://127.0.0.1:7867/v1"
env_key = "XHX_API_KEY"
wire_api = "responses"
```

**任何 OpenAI SDK**：`base_url=http://127.0.0.1:7867/v1`。

**生图**（OpenAI 兼容，模型名 `raccoon-image-gen`，与 chat 共用账号池与鉴权）：

```bash
curl -X POST http://127.0.0.1:7867/v1/images/generations \
  -H "Authorization: Bearer <api_key>" -H "Content-Type: application/json" \
  -d '{"prompt":"a red apple","size":"1024x1024","quality":"low"}'
```

- `size` 有最小像素预算（约 1024²，更小的 512x512 会被上游拒绝，网关自动归一）；
- `quality` 支持 `low`（17–35s）/ `high`（110–260s，质量显著更高）；
- 图生图用 `POST /v1/images/edits`（multipart：`image` / `prompt` / `size`）；
- 返回 `data[0].b64_json`；`model` / `request_id` 由网关补齐（上游不返回）。

## 安全与合规

- **非官方、未获授权**：本文与上游服务商无任何关系，仅用于**本人授权账号**在本机 / 私有环境下的协议互操作。
- **凭证**：`auths/*.json` 以 0600 明文保存，目录不得进入备份、同步盘或共享范围；仓库不含任何账号、token 或密钥。
- **鉴权**：`api_key` 为空时 `/v1/*` 与 `/panel/api/*` 不鉴权，仅适合 `127.0.0.1` 或可信内网；公网部署必须设密钥并前置 HTTPS 反代与访问限流。
- **合规边界**：不得用于搭建对外中转站、共享他人账号、批量注册小号或售卖额度；作者不承担使用后果。

## 行为与边界

- **模型名**：`/v1/models` 来自上游目录（`visible:false` 不展示），目录拉不到时回落到内置单条兜底（`raccoon-090dd3`）；
  未知模型直接 400，不打上游。客户端写死的 `gpt-4o` / `gpt-4o-mini` / `gpt-4.1` / `gpt-4` /
  `gpt-3.5-turbo` / `gpt-5` 与所有 `claude-*` 都映射到 `upstream.DefaultConfigName`（`raccoon-090dd3`）。
  别名目标必须是目录里存在的模型——`TestModelAliasTargetsExist` 兜着这条。
- **错误口径**：除客户端主动取消/断开（499）外，所有上游错误都换号重试：400/422/业务错误用基础预算
  （`retry.max_rotate`，默认 3 次尝试），429/5xx/额度/凭证失效用宽预算（`max_rotate + busy_rotate`，默认 9 次）；
  每次换号前短退避；预算耗尽后保留最后一次上游状态码与原文。401 先续期同号再重试一次；429 软冷却 + 全局闸门限速；
  流里 `{"error":…}` 不算成功（会触发换号）。请求记录/运行日志里可看到 `attempts` 与逐次尝试轨迹 `trail`，可按 `retried=yes|no` 筛选。
- **凭证失效自动禁用**：任一链路（对话/生图、刷新 token、批量刷新积分、新手任务/礼包、补全手机号、打卡挑战等）
  遇到 401 凭证失效，或 403 `platform account unavailable`（账号被上游禁用），立即禁用本地账号；若账号有保存密码，
  后续密码登录/续期成功会自动重新启用。
- **200109 风控锁 / 200114 无权访问模型服务**：上游账号级限制。200109（HTTP 429，文案「检测到异常调用/非官方客户端」）
  不是限流，重试会被记为新的异常调用并延长/加重风控；200114（HTTP 403「当前请求无权访问模型服务」）是账号级模型服务
  限制（余额/设置/模型目录接口仍 200，chat 与生图均 403 200114；2026-12-27 实测 45 个 200114 账号全部如此，
  重登/换 token/换出口 IP 均无效，两天内 0 个自行恢复，属近似终态）。200109 命中后走递增冷却（3h→6h→12h，连续命中才升档、成功清零；旧版 1m 起步的阶梯会在锁定期内反复探测并把档位推到 12h）；200114 首次冷却 6h，连续第 2 次自动禁用。冷却期间不再选中，余额刷新/保活等后台链路跳过它；面板「批量测活」对冷却账号、「复测禁用」对 200114 自动禁用账号发最小 chat 探活请求（账号行「测活」可单号测活，`POST /panel/api/accounts/{uid}/probe`，200114 禁用号测活通过会自动重新启用），恢复则解除冷却/重新启用、仍风控继续冷却、200114 到期后再命中自动禁用。注意 200114 账号的 `model_catalog` 仍返回 200，测活统一走最小 chat 请求（不能拿模型目录接口当恢复依据）。出站身份对齐官方桌面端
  （Electron UA、`X-Request-Id`、`x-client-os-version`、`X-RACCOON-Session-ID`/`Turn-ID`/`Call-Kind`；不发
  `X-Client-Device-ID`，避免 device_session_mismatch）。另按单账号每分钟 token 吞吐做选号预算
  （`pool.max_tokens_per_min`），避免热点账号被打到风控线。
- **非流式**：上游对 `stream:false` 回普通 JSON，网关把它摊成同形状的一帧再走同一套管道。
- **不注入提示词**、不改消息序列。上游不认 `reasoning_effort` 档位；它自己回的 `reasoning_content` 会作为 thinking 内容下发。
- 积分单价没有可信公开表，用量页只记 token，不编造金额。
- **一次性新手礼包（桌面端 + 移动端，各 3000 分）**：入池（saveAccount）后立即异步领一次（遇单飞锁退避重试 5 次），
  面板「领新手礼包」强制问上游；`granted:false` 是上游的幂等回执（早领过），不是失败。面板「新手任务」只读展示任务完成度与邀请码。
- **每日积分**：每日 300 分手动领取（见上），面板不自动化。

## 开发

```bash
go build ./...
go test ./...          # internal/server 用 httptest 假上游覆盖三协议 × 流/非流 × 工具调用
go test -race ./...
```

### 发版

不跟上游 `1.x`。发版是打时间标签并推送，工作流看到 `v*` 才创建 Release。版本号是上海时间，形如
`v2026.9.26.711`（日期 + 小时不补零 + 两位分钟），标签、Release、二进制用同一个号（面板会自己加 `v`）。
不要打 `v1.x` 标签，也不要手改 `appVersion`。

```bash
# 本机 Windows/git-bash 无 tzdata 时 `TZ=Asia/Shanghai date` 会静默回落 UTC（早 8 小时），显式加 8 小时：
VERSION=$(TZ=Asia/Shanghai date +%Y.%-m.%-d.%-H%M)
[ "$(TZ=UTC date +%H)" = "$(TZ=Asia/Shanghai date +%H)" ] && VERSION=$(date -u -d '+8 hours' +%Y.%-m.%-d.%-H%M)
git tag "v$VERSION"
git push origin "v$VERSION"
```

本地构建不注入，面板显示 `dev`。同一分钟再发才会撞号。

## 血统与致谢

本仓的派生来源与致谢见顶部说明；面板形态与目录结构沿用基线，问题在本仓处理，不向上游基线仓报。

## License

MIT，见 [LICENSE](LICENSE)。
