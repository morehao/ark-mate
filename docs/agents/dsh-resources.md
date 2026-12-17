# dsh 资源初始化：桌面端 vs ark-mate

> 从仓库根 `AGENTS.md` 拆出的分册（2026-11-08）。本册回答一个问题：**dsh 官方桌面端在初始化时会准备、注册、注入哪些资源，ark-mate 用 `mate-acp` 组合补了哪些、刻意不补哪些**——并给一份「升 dsh 版本时要同步的锚点清单」，让 dsh 滚动升级时可长期跟踪。
>
> **事实源是代码，不是本文**：dsh 侧事实在 dsh 源码 checkout（`dsh-v0.3.0-rc.3`，下文路径以该 tag 为准，根为 `deepseek-harness`）；ark-mate 侧事实在本仓 `backend/internal/infra/dsh/` 与 `frontend/apps/desktop/scripts/primary-runtime/`。本文只写「当前磁盘/源码上真实存在什么」+ 来源路径；与代码冲突时以代码为准。
>
> **不做的事**：本文不描述 ACP 适配面本身（启动形态、鉴权、会话结算、凭据纪律等）——那是 [`dsh-acp-adaptation.md`](../dsh-acp-adaptation.md) 的主题；本文只补「资源初始化」这一横向切面，二者交叉引用。

## 0. 一句话结论

dsh 官方把「能力」切在 **profile 模板 × bundle 的 patch** 上：`acp` 模板只挂 `dsh-base + dsh-acp-app`（**只有 ACP 传输，没有 office、没有任何文件交付插件**），而要「生成 office 文件 + 交付给用户」的全部资源都在 **`sdk-app` / `web-app`** 这两个 bundle 里。ark-mate 跑的是 ACP 传输，所以它**自建 `mate-acp` profile**（基座 = acp 模板），再用 `cordis.patch.yml` 覆写层把 office block（`office-kit` / `tool-document` / `workspace-dependencies` / `skill-office`）+ `present` + `deliverable-file-references` + `time-context` + `tool-ask-user` 声明式补回来；office 所需的 Python/Node/pnpm 运行时**不在 dsh 载荷目录内**（dsh 官方同样把它放在独立的 `primary-runtime` 载荷里，并非只有 ark-mate 要），ark-mate 只是**自随一份逐字节相同**的 `primary-runtime`，经 1 个 `DSH_PRIMARY_RUNTIME` env 注入。**「要不要 Python」两边一样，「Python 从哪来、怎么送到运行时前面」两边不同。**

## 1. 两套初始化范式总览

| 维度 | DSH 桌面端（官方） | ark-mate（`mate-acp`） |
| --- | --- | --- |
| 组合单元 | **profile 模板** `acp` / `web` / `headless` / `sdk` / `sdk-preset` / `sdk-minimal` / `cua-mcp`（`packages/util/official-bundles/src/bundles.ts:10-32`） | 自建持久 profile **`mate-acp`**（`backend/internal/infra/dsh/profile.go:31`），bundles 取 acp 模板同款 `[dsh-base, dsh-acp-app]`（`profile.go:35-48`） |
| 能力面来源 | bundle 的 `cordis.patch.yml`（`dsh-base` 576 行核心管线 + 各 app bundle 追加） | dsh-base（acp 已含）+ 自己的 `cordis.patch.yml` 覆写层（`profile.go:94-135`） |
| office 能力 | 在 `sdk-app` / `web-app` 里（见 §2） | 覆写层逐字搬 office block（`profile.go:94-135`） |
| office 运行时（Python/Node/libreoffice） | 同样来自 `primary-runtime` 载荷（含 Python），由 runtime-bootstrap 在进程启动前 set `DSH_PRIMARY_RUNTIME`（或改走不带 Python 的 `DSH_OFFICE_SIDECAR`）（`python/sdk-runtime/runtime-bootstrap.mjs:88-110`） | **自随一份逐字节相同的 `primary-runtime` 载荷**，`BundledEnv` 派生 1 个 env（`DSH_PRIMARY_RUNTIME`）经 `reg.SetLaunchEnv` 注入（`profile.go:371-380`、`backend/internal/bootstrap/assembly/prepare_runtime.go:65-83`） |
| 资源随包布局 | `<Resources>/runtime/` = `primary-runtime/` + `bin/node` + `cli/` + `versions.json`（`apps/desktop/scripts/prepare-runtime.ts:52-78`）；dsh 载荷在 `payloads/dsh/<ver>/`。0.3.0 起不再产出 `office-skills/`（skill assets 随 dsh 载荷的 `dsh-skill-office/assets`） | dsh 载荷随包（`resources/payloads/dsh/0.3.0-rc.3/`，`release.json` 的 `payloads[]` pin）；`primary-runtime` 由 `make desktop/payloads` 装配（设计口径见 §4） |
| 交付声明（present） | `sdk-app:106-107`（`web-app` 经 preset 挂，`web-app/presets/standard.patch.yml:128-129`） | 已补入覆写层（`profile.go:122-123`） |
| 交付提示词 | `deliverable-file-references`（`sdk-app:112-113`、`web-app/cordis.patch.yml:441-442`） | 已补入覆写层（`profile.go:125-126`）；另经身份 overlay 的 `personaSuffix` 追加一条「成品全部 present」的部署级口径（见 §2.1） |
| skill 发现根 | `config.agentsHome ?? $DSH_AGENTS_HOME ?? ~/.agents`（`packages/util/home-paths/src/index.ts:140-155`） | 投影到 `${HOME}/.agents/skills`，**刻意不注入 `DSH_AGENTS_HOME`**（`backend/internal/infra/dsh/adapter.go:51-58`；理由见 `dsh-acp-adaptation.md` §3） |

## 2. 能力面逐项对照（profile / bundle 层）

**判据**：`dsh-base` 不含以下任何一个文件交付插件（`base/cordis.patch.yml` 里 `present`/`workspace`/`deliverable-file-references`/`file-reference-local`/`connection` 的 `id:` 命中数均为 0，实测）；它们只在 `sdk-app` / `web-app` 的 patch 里被 `insert`。

| 资源 / 插件 | DSH 桌面端官方落点 | ark-mate 现状 | 说明 |
| --- | --- | --- | --- |
| `office-kit` | `sdk-app:53-56` | ✅ 覆写层 `profile.go:102-105` | office block 之一；`outputDirectory: !!js dshHomePath('office-kit', 'outputs')` |
| `tool-document` | `sdk-app:59-60` | ✅ 覆写层 `profile.go:107-108` | office block 之一（`document_render` / `document_convert` / `document_recalculate` 的工具注册） |
| `workspace-dependencies` | `sdk-app:62-66` | ✅ 覆写层 `profile.go:110-114` | office block 之一；`disabled: !!js "!process.env.DSH_PRIMARY_RUNTIME"` 门控 |
| `skill-office` | `sdk-app:68-71` | ✅ 覆写层 `profile.go:116-119` | office block 之一；只 `pythonEnvironment`（0.3.0 已无 `assetRoot`/`cli`/`node` 键） |
| `present`（`dsh-tool-present`） | `sdk-app:106-107`（`web-app` 经 preset：`web-app/presets/standard.patch.yml:128-129`） | ✅ 覆写层 `profile.go:122-123` | 模型产出文件后声明交付物 |
| `deliverable-file-references` | `sdk-app:112-113`、`web-app:441-442` | ✅ 覆写层 `profile.go:125-126` | 交付行为系统提示词 |
| `workspace` | `sdk-app:90-91`、`web-app:97-98` | ❌ 未补 | P1：present 的 cwd 路径基准（见 §5） |
| `file-reference-local` | `sdk-app:109-110`、`web-app:103-104` | ❌ 未补 | P1/P2：`@file` 补全；取决于 ACP 是否暴露该交互面 |
| `connection` / `file-upload` | `sdk-app:84-85` / `87-88` | ❌ 未补 | P2/不相关：ACP 已有传输；上传走平台 attachmentstore |
| `time-context` | `web-app/presets/standard.patch.yml:19-20`（sdk-app:97-98） | ✅ 覆写层 `profile.go:130-131` | 时间上下文（当前时间/时区/经过时长）；inject `['agents','sessionProjections']` 均由 base 满足 |
| `tool-ask-user`（`ask_user_question`） | `web-app/presets/standard.patch.yml:114-115`（sdk-app:103-104） | ✅ 覆写层 `profile.go:133-134` | 模型侧结构化提问；平台 elicitation 卡片通道入口；inject `['tools','userQuestions']` 均由 base 满足（`ctx.userQuestions` = base 的 `dsh-user-questions`） |
| `schedule` / `tool-schedule` | `sdk-app:93-95`、`100-101` | ❌ 未补 | 不相关：平台有自建 automation（两套事实源冲突，见缺口笔记 §6，故刻意不补） |

> 说明：`web-app` 里的 `dsh-client-ui-*`（`web-app/cordis.patch.yml` 大量）是 Web 前端渲染层，ark-mate 桌面 ACP 不渲染 dsh Web 前端，**全部不相关**，不列。

### 2.1 交付口径：全部 present + 过程产物落临时区（personaSuffix 覆盖）

**问题一（声明不全）**：`present` 工具自身的描述写死了「Usually the 1-2 most important deliverables; at most 4 per call.」（`@deepseek-ai/dsh-tool-present/lib/index.js`）。这句在**插件内部硬编码**，没有 config 面能改（只有 `maxFiles`，默认 8，且只影响硬上限的报错阈值，不影响模型读到的文案）。于是模型一次生成多格式成品时，常只挑 4 个 present，其余只写盘不入库——平台侧 `workartifact` 又**只认 present**（见 [`resolve.go`](../../backend/internal/infra/workartifact/resolve.go)），结果卡片与「产物」都只覆盖被 present 的那几个。

**问题二（过程产物污染工作区）**：0.2.x 时代 office 各子 skill（`office-docx` 等，逐字与上游一致、不可改）明确要求「**Keep source scripts, intermediate files, and final documents in the task workspace**」——构建脚本、中间产物会和成品一起留在交付目录。同一 `default` 工作区被后续会话复用时，模型会把上一次残留的 `build/*.py` 当现成捷径直接改数重跑，**绕过 office 子 skill 的校验链**（`office-recalculate`/`office-render`）。复盘见会话 `ses_01M6ZKC9ZKN5X5427HZPTDEZB1`：只加载了 `office` 路由与 `office-export-pdf`，没走 `office-docx/pptx/xlsx`，正是捡了残留 `build/`。**0.3.0 起 7 条 office skill 收成 1 条 `office`**（`dsh-skill-office/assets/office/SKILL.md`），工具改叫 `document_render` / `document_convert` / `document_recalculate`（`office_*` → `document_*`）——这条约束仍然成立（`personaSuffix` 照旧）。

**做法**：`deliverable-file-references`（一方指导）里没有这两条约束，且排在系统提示较前位置。平台用 `system-prompt` 的 **`personaSuffix`** 键（部署级**后置段**，排在一方指导之后，能压过前面的默认口径）追加统一约束：**① 本轮所有面向用户的成品都要 present（一次可到 8 个），脚本/中间文件不要 present；② 过程产物「落点优先」——构建脚本与中间文件放会话的过程产物目录 `<cwd>/.scratch/`（或系统临时目录），交付目录只留成品；若已落在交付目录，present 完毕后清理掉**。以「落点为主、清理为辅」（借官方 dsh 的「scratch 归 temp」世界观：过程产物不进交付目录，就从源头避免被下一会话捡到）。**平台侧另做了结构性收口**：`internal/core/scratch` 定义 `.scratch/<session_id>/` 约定——会话启动建目录、归档/启动孤儿清理、抽取层对 `.scratch/` 前缀拒绝登记（过程文件永不进资料库）、界面隐藏该目录（平台侧设计机制见 [`identity.md`](identity.md) §3.1）。文案唯一事实源在 [`internal/domain/identity/identity.go`](../../backend/internal/domain/identity/identity.go) 的 `personaSuffix`，经 [`dsh/identity.go`](../../backend/internal/infra/dsh/identity.go) 的 `buildIdentityPatch` 写成 `personaSuffix: |-`（为空时**不写该键**）。这样**不动 dsh 插件源码、不改 `present` config**，只借 dsh 官方 `system-prompt` 配置面，载荷仍逐字节与上游一致。

> 备注（官方 dsh 对照）：官方 dsh 桌面端**并不清理**工作区里的 build 脚本（无 turn/会话收尾清理机制；同一 Workspace 的会话共享 cwd），它的诱因更弱是因为①默认工作区是专用干净目录、②把「scratch 放 /tmp」当模型约定、③`present` 可引用 workspace 外文件——即「落点分层」而非「事后清理」。所以本条优先学它的「落点」，清理只作兜底。

**升级锚点**：`personaSuffix` 是 dsh `@deepseek-ai/dsh-system-prompt` 的 `Config` 正式字段（`lib/types/index.d.ts` 的 `Config.personaSuffix`）。升级 dsh 时确认该键仍在 schema；`upgrade_probe` 的 `--dump-config-schema` 会因未知键而报错，从而在升级时暴露。

## 3. 逐资源初始化动作 × 落点 × env × 来源

### 3.1 dsh 载荷（不含 Python；Python 另在 primary-runtime，见 §3.2）

- **是什么**：`@deepseek-ai/*` 插件集 + 随包 `npm` + `libreoffice-kit(+platform)` + office skill 资产（0.3.0 起只剩单个 `office` skill：`dsh-skill-office/assets/office/SKILL.md`），**不含 Python**。
- **ark-mate 落点**：`frontend/apps/desktop/resources/payloads/dsh/0.3.0-rc.3/`（`payload.json` 记 `version=0.3.0-rc.3`、`files=26182`、`bytes=495684903`、`nodeAbi=149`）；由 `release.json` 的 `payloads[]` pin 版本。
- **入口**：`node_modules/@deepseek-ai/dsh/lib/bin.js`（`payload.json` 的 `entry`）；平台侧经 `MATE_DSH_ENTRY` 指到它（`profile.go:393-433` 上溯推导 office-skills / primary-runtime）。
- **来源**：dsh `python/sdk-runtime/runtime-bootstrap.mjs`、`apps/desktop/scripts/prepare-runtime.ts`。ark-mate 侧 `frontend/apps/desktop/scripts/prepare-primary-runtime.mjs`（装配入口）。

### 3.2 primary-runtime（Python + Node + pnpm）——ark-mate 自随，内容与官方相同

> **先澄清「谁需要 Python」**：Python 是 **office 生成能力**的依赖，不是 dsh 底座的依赖。DSH 官方要 office 的那套 bundle（`sdk-app`/`web-app`）**同样需要 Python**，它的 `primary-runtime` 载荷里就带 Python 3.12.14；ark-mate 因为主动给 `acp` 基座补了 office 能力，所以同样继承这条依赖。**两边「要不要 Python」一致，差异只在「从哪来、怎么送进运行时」**：dsh 走 runtime-bootstrap 包壳在启动前 set env，ark-mate 在本进程里用 `BundledEnv` 派生注入。**不需要 Python 的例外**：`DSH_OFFICE_SIDECAR` 布局只带 standalone node + libreoffice-kit（供只渲染/转换、不跑 Python 脚本的场景）。

- **是什么**：python-build-standalone **Python 3.12.14**（`pythonRelease=20260901`）+ 独立 **Node 24.22.3** + pnpm + 14 个随包 Python 库。0.3.0 起不再产出 `office-skills/`（skill 资产随 dsh 载荷的 `dsh-skill-office/assets`）。
- **14 个库**（`frontend/apps/desktop/scripts/primary-runtime/lock.json` `pythonPackages`）：numpy 2.3.5、pandas 3.0.1、python-dateutil 2.9.0.post0、six 1.17.0、tzdata 2025.2、python-docx 1.2.0、python-pptx 1.0.2、openpyxl 3.1.5、Pillow 12.3.0、lxml 6.1.3、XlsxWriter 3.2.9、pypdf 6.21.4、typing_extensions 4.16.0、et_xmlfile 2.0.0。
- **与官方一致性**：`lock.json` 与 dsh checkout 的 `scripts/primary-runtime/lock.json` **字节相同**（md5 一致，逐项 `nodeVersion`/`pythonVersion`/`pythonRelease`/`pythonPackages`/`targets`/`wheels` 全同）。`prepare.ts` 相对官方只有 2 处本地改动（import 路径相对化、wheel 解包改用系统 `unzip` 规避 Node 26 的 `extract-zip` promise 不 resolve bug），**不改变产物**；装配入口 `prepare-primary-runtime.mjs` 因 `import.meta.main` 是 Bun/Deno 专有而自写（Node 直跑 prepare.ts CLI 分支会静默 exit 13）。
- **落盘状态**：`resources/payloads/primary-runtime/` 由 `make desktop/payloads` 装配（本机已落盘，`runtime.json` `node=24.22.3`）；装好的 primary-runtime 经 `dsh --profile mate-acp --dump-config` 验证过 office block + present/deliverable + ACP 全在场。
- **降级语义**：无 primary-runtime 时 `BundledEnv` 返回 nil → office env 不注入 → 覆写层门控如实关闭 office（agent 退回自带工具链，不误开、不拒启）。
- **来源**：`frontend/apps/desktop/scripts/primary-runtime/{lock.json,prepare.ts,smoke.py,prune-python-tests.ts,npm-platform.ts}`、`frontend/apps/desktop/scripts/prepare-primary-runtime.mjs`。

### 3.3 env 注入（1 个随包 office runtime env）

| Env Key | 指向 | ark-mate 派生点 |
| --- | --- | --- |
| `DSH_PRIMARY_RUNTIME` | primary-runtime 载荷目录（含 `runtime.json` + `dependencies/`） | `BundledEnv` `profile.go:371-380`；目录由 `ResolveBundledDirs` 推导（`profile.go:393-433`） |

- **0.3.0 起的收口**：`BundledRuntimeEnvKeys` 从 4 个收成 1 个（`BundledRuntimeEnvKeys = []string{"DSH_PRIMARY_RUNTIME"}`，`profile.go:308-310`）。0.2.x 的 `DSH_BUNDLED_OFFICE_SKILLS` / `DSH_BUNDLED_OFFICE_CLI` / `DSH_BUNDLED_OFFICE_NODE` 三个键已无读者（0.3.0 的 office block 只读 `DSH_PRIMARY_RUNTIME`）——`BundledEnv(primaryRuntime, officeSkills string)` 签名不变（两参，`officeSkills` 仅占位），返回 `DSH_PRIMARY_RUNTIME=<pr>` 一条，`primaryRuntime==""` → nil。`ResolveOfficeCLI` / `ResolveOfficeNode` 仍保留（officeconv 的 office 预览仍用，libreoffice-kit 0.2.5 仍导出 `./cli`）。
- **派生与注入链路**：`ResolveBundledDirs()`（`profile.go:393-433`，优先 `MATE_DSH_BUNDLED_RUNTIME`/`MATE_DSH_BUNDLED_OFFICE_SKILLS` 显式指定，否则由 `MATE_DSH_ENTRY` 推导，且校验 `runtime.json` / `office/SKILL.md` 存在） → `BundledEnv(...)`（`profile.go:371-380`，`primaryRuntime` 为空即返回 nil） → `PrepareRuntimeEnv`（`prepare_runtime.go:31-84`）在**每一处真正拉起底座前**调用，经 `reg.SetLaunchEnv` 写入 dsh 的 `Launch.Env`。
- **不相关的官方 env**（记录以免误补）：`DSH_OFFICE_SIDECAR`（另一种 sidecar 资源布局，ark-mate 走 primary-runtime 一种即可）、`DSH_RESOURCE_CACHE`/`DSH_PTC_RUNTIME_NODE`/`DSH_SUBPROCESS_RUNNER`（runtime-bootstrap 打包壳内部机制，ark-mate 直接 `node bin.js` 不经过）、`DSH_AGENTS_HOME`（**刻意不注入**，理由见 `dsh-acp-adaptation.md` §3）。

### 3.4 profile 落盘（mate-acp 四份文件）

- **落点**：`<DSH_HOME>/profiles/mate-acp/`（`ProfileDir` `profile.go:260-262`；`DSH_HOME = <MATE_HOME>/runtime/dsh`）。写入函数 `ProvisionProfile` `profile.go:272-278`（幂等 `writeIfChanged`），调用点 `prepare_runtime.go:39-43`。
- **四份文件**（`profile.go:170-177` 装配）：
  - `package.json`：`dsh.profile.bundles = [dsh-base, dsh-acp-app]`（`profile.go:35-48`）。
  - `cordis.yml`：空 entry 列表 `[]`（树靠 bundles + patch 组合）。
  - `cordis.patch.yml`：**覆写层**（`profile.go:94-135`）—— office block（office-kit / tool-document / workspace-dependencies / skill-office）+ present + deliverable-file-references + time-context + tool-ask-user。
  - `pnpm-workspace.yaml`：`packages: [.]`、`nodeLinker: hoisted`、`autoInstallPeers: false`。

### 3.5 平台侧其它初始化 / 投影（与 dsh 加载相关的落点）

| 资源 | 落点 | 来源 |
| --- | --- | --- |
| `DSH_HOME` 隔离 | `<MATE_HOME>/runtime/dsh`（`LauncherFallback: true`） | `adapter.go:57-58` |
| skill 投影 | `${HOME}/.agents/skills/<id>/SKILL.md`（最低优先 rank 500） | `adapter.go:176-195`；物化 `backend/internal/core/capability/skill_materialize.go` |
| 原生凭据文档 | `<$DSH_HOME>/.credentials.yaml`（`NativeDoc`，0600） | `adapter.go:96-122`；`credentials.go` |
| 模型清单 overlay | `<$DSH_HOME>/mate-models.patch.yml`（经 `--patch` 递入） | `adapter.go:89-94` |
| 身份 overlay | `<$DSH_HOME>/mate-identity.patch.yml`（经 `--patch` 递入 `system-prompt`） | `adapter.go`、`identity.go:38` |

## 4. 版本跟踪清单：升 dsh 版本时要同步的锚点文件

**触发条件**：升级随包 dsh 载荷版本（`frontend/apps/desktop/release.json` 的 `payloads[].version` + `resources/payloads/dsh/<ver>/`）时，逐一核对下列锚点，确保 `mate-acp` 覆写层与随包运行时仍与上游一致。

| # | 锚点文件（ark-mate 侧） | 对应 dsh 上游来源 | 核对内容 |
| --- | --- | --- | --- |
| A1 | `backend/internal/infra/dsh/profile.go` 的 `profilePatchYML`（`:94-135`） | `packages/bundle/sdk-app/cordis.patch.yml` 的 office block（`:52-72`：office-kit `53-56` / tool-document `59-60` / workspace-dependencies `62-66` / skill-office `68-71`）+ present/deliverable（`:106-107` / `112-113`）；`time-context` / `tool-ask-user` 来自 `web-app/presets/standard.patch.yml:19-20` / `114-115` | insert 的 id / name / `disabled: !!js` 门控 / config getter 是否逐字一致；`time-context` / `tool-ask-user` 的 name 与 inject 依赖是否仍由 base 满足；上游改了字段要同步。0.3.0 起 **没有 `office-to-pdf`**（上游已删），反过来多了 `office-kit` + `tool-document` |
| A2 | `backend/internal/infra/dsh/profile.go` 的 `BundledRuntimeEnvKeys`（`:308-310`）与 `BundledEnv`（`:371-380`） | `python/sdk-runtime/runtime-bootstrap.mjs:88-110` | **1 个** env key（`DSH_PRIMARY_RUNTIME`）是否仍是上游读的那一个；0.3.0 起 `DSH_BUNDLED_OFFICE_*` 三个键已无读者（`BundledRuntimeEnvKeys` 收成 1 个）；`DSH_BUNDLED_OFFICE_CLI` 不再上 env（`ResolveOfficeCLI` 只供 officeconv 预览用） |
| A3 | `frontend/apps/desktop/scripts/primary-runtime/lock.json` | dsh `scripts/primary-runtime/lock.json`（同 tag） | `nodeVersion`/`pythonVersion`/`pythonRelease`/`pythonPackages`/`targets`/`wheels` 逐项，最好重新 md5 比对（0.3.0-rc.3：nodeVersion 24.22.3，pythonPackages 增 `pypdf`） |
| A4 | `frontend/apps/desktop/scripts/primary-runtime/prepare.ts` | dsh `scripts/primary-runtime/prepare.ts` | 本地那 2 处改动（import 相对化、系统 unzip）是否仍成立；上游新增字段是否需带上 |
| A5 | `frontend/apps/desktop/scripts/prepare-primary-runtime.mjs` | dsh `apps/desktop/scripts/prepare-primary-runtime.ts` | 0.3.0 起上游入口**没有 `skillSource`**（`prepare.ts` 的 `skillSource`/`prepareOfficeSkillAssets` 已删，本仓 `prepare-primary-runtime.mjs` 的 `skillSource` 传参也已删）；`dsh-tool-workspace-dependencies` 软链方式是否随上游入口变化 |
| A6 | `backend/internal/infra/dsh/adapter.go` 的 `Isolation`/`Projections`/`ModelConfig`/`Credential` | dsh `packages/skill/skill-filesystem`、`packages/util/home-paths`、凭据/配置面 | `DSH_HOME` 落点、`~/.agents/skills` 默认根、`.credentials.yaml` 文档形态、`--patch` 契约是否变 |
| A7 | `backend/internal/bootstrap/assembly/prepare_runtime.go` | 上游 app-boot 的 profile 初始化时机 | 拉起底座前的准备动作是否仍覆盖所有本机 spawn 路径 |
| A8 | `frontend/apps/desktop/package.json` 的 `electron`（+ `frontend/apps/desktop/release.json` 的 `electron`/`node`/`nodeAbi`） | dsh `pnpm-workspace.yaml` 的 `minimumReleaseAgeExclude`：`node-addon-require-builtin@0.1.10` 一族（`:93-103`，注释「This addon release recognizes the Electron 44.11.5 Node/V8 fingerprint used by Desktop」）+ `electron@44.11.5`（`:130`，注释「Desktop packaging requires this Electron fingerprint with node-addon-require-builtin 0.1.10」） | **Electron 版本的锚**：该 addon 的 V8 指纹白名单是精确匹配、fail-closed（0.1.10 内只有 44.0.0 / 44.7.0 / 44.11.5 三组），`electron@<ver>` 与 `node-addon-require-builtin@<ver>` 这一对 exemption **成对**出现、逐字相同 = 上游唯一证明的 Electron 版本；追最新（44.13.x）会启动即炸 `unsupported Electron runtime fingerprint`。0.3.0-rc.3 是 `electron@44.11.5` + `node-addon-require-builtin@0.1.10` → Electron 精确 44.11.5、engines.node `^24.22.3 \|\| >=26.13.1` |

**验证口径**：改完跑 `cd backend && go test ./internal/archtest/` + 真机 `dsh --profile mate-acp --dump-config`，确认 office block（office-kit / tool-document / workspace-dependencies / skill-office）/ present / deliverable-file-references / ACP 全在（无 `office-to-pdf`；`x-cordis.complete` 不再是判据——见下）。`--dump-config-schema` 门自 0.3.0 起是**基线相对**（执行计划 §3.1 改判）：0.3.0-rc.3 上游 intrinsic 让 `x-cordis.complete` 恒 false、exitCode 恒 1（`upstream-skills` + `tool-document` 的 `activationSkills` 让 schema 投影 entry status=partial），旧三条 `exit0 + complete=true + 诊断空` 不再成立；现在判**候选相对同 profile 无 patch 基线无新增诊断、complete 一致、退出码一致**（基线不可用时退回旧三条，fail-closed）。`smokePrimaryRuntime` 只验 Python 导入与 docx/pptx/xlsx 往返，**不触达 present/交付**，交付链需另做端到端冒烟（生成 .pptx → present → 平台登记为交付物）。

## 5. 已知脆弱点与缺口（供升级时留意）

- **F6（0.3.0 已关闭）· `office-to-pdf` 已是过去式**：0.2.x 时代 `office-to-pdf` 只由 `web-app` 声明、`sdk-app` 没有，ark-mate 的 `mate-acp` 从 web-app 那条链把它借进覆写层——那是当时的缺口。**0.2.2-alpha.3 起上游把它改名成 `office-kit`**（`docs/upgrade-guide/v0.2.2-alpha.3/office-kit-package/`），0.3.0-rc.3 的 dsh 载荷里已**没有 `office-to-pdf`**（全仓 `grep` 零命中）。`mate-acp` 覆写层按 0.3.0 sdk-app 的 office block 重写（office-kit / tool-document / workspace-dependencies / skill-office），不再有这一条；升级核对时确认旧 id 不出现在 `--dump-config`（`profile_test.go` 断言 `office-to-pdf` 不在）。
- **`workspace` 缺失（P1）**：`present` 校验「路径在当前 cwd 内」依赖 dsh `workspace` 服务（`tool-present/README.md`），而 `mate-acp` 未挂 `workspace`（`sdk-app:90-91`）。目前 present 已补、workspace 未补，交付链端到端需实测 cwd 来源是否被满足。
- **`file-reference-local` 缺失（P1/P2）**：取决于 ACP 是否暴露 `@file` 交互面；不影响 office 生成/交付硬链。
- **`primary-runtime` 未随包落盘时**：`BundledEnv` 返回 nil，覆写层门控把 office 关闭（如实降级）；`prepare_runtime.go:68` 会打 WARN「未解析到 ark-mate 自带的 office 随包资产」。这是设计内降级，不是缺陷。
- **`prepare.ts` 走系统 `unzip`**：构建机（mac/linux）须有 `unzip`，否则回落 `extract-zip`（Node 26 上有 bug；运行在 Node 24 场景实际安全）。

## 相关分册

- 适配面（启动形态、鉴权、会话结算、凭据纪律、模型清单交付、权限投影）：[`dsh-acp-adaptation.md`](../dsh-acp-adaptation.md)。
- office 能力排查叙事：[`office-capability.md`](../office-capability.md)。
- 构建形态与运行配置（构建期固定 runtime、随包载荷与 `doctor --verify-payload`）：[`build-and-runtime.md`](build-and-runtime.md)。
- 本机隔离纪律（读写底座 home 的约束）：[`isolation.md`](isolation.md)。
