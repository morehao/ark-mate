package assembly

import (
	"context"
	"fmt"
	"github.com/morehao/ark-mate/internal/core/failure"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/morehao/ark-mate/internal/config"
	"github.com/morehao/ark-mate/internal/control/sessions"
	"github.com/morehao/ark-mate/internal/control/slo"
	"github.com/morehao/ark-mate/internal/core/credential"
	"github.com/morehao/ark-mate/internal/core/eventbus"
	pkgidentity "github.com/morehao/ark-mate/internal/core/identity"
	"github.com/morehao/ark-mate/internal/core/resource"
	productidentity "github.com/morehao/ark-mate/internal/domain/identity"
	"github.com/morehao/ark-mate/internal/drivers/mechanism"
	doctorfacts "github.com/morehao/ark-mate/internal/drivers/mechanism/doctor"
	"github.com/morehao/ark-mate/internal/drivers/registry"
	"github.com/morehao/ark-mate/internal/drivers/runtimeconn"
	"github.com/morehao/ark-mate/internal/drivers/transfer"
	"github.com/morehao/ark-mate/internal/middleware"
	"github.com/morehao/ark-mate/internal/middleware/authn"
	"github.com/morehao/ark-mate/internal/router"

	"github.com/morehao/ark-mate/internal/infra/apphost"
	"github.com/morehao/ark-mate/internal/infra/attachmentstore"
	"github.com/morehao/ark-mate/internal/infra/procreg"
	"github.com/morehao/ark-mate/internal/persistence/store"
	"github.com/morehao/ark-mate/internal/runtime"
	"github.com/morehao/ark-mate/internal/sessionruntime"
	"github.com/morehao/golib/filestore"
	"github.com/morehao/golib/glog"
)

// ——— P5a：启停的**声明序列** ———
//
// 改造前这些动作是 `Init` 里 380 行的顺序散文：启动顺序、critical 与否、关闭顺序全部藏在
// "读下来就懂了"的控制流里。失效方式都不会让测试变红：
//
//	① 少起一个后台循环（空闲回收 / 自动化调度）⇒ 功能"看起来正常"，只是永远不触发；
//	② 关闭顺序与启动不对称 ⇒ 退出时偶发丢数据（transcript 尾部、在途轮次）；
//	③ 把只该 WARN 的步骤写成 critical ⇒ 某个可选目录缺失就起不来。
//
// 现在每一行是一个 `registry.Step`：名字、阶段、critical、启动/关闭超时、Start/Stop 都是
// 显式的。逐条对照表见 `.dsh/docs/plans/2026-10-17-p5a-registry-assembly-table.md`。
//
// **装配事实与装配动作分开**：`registry.Planes` 拥有领域平面（只构造、不读盘），本文件只按
// 顺序把配置与库句柄交给它们。这样核心、网关子进程与 doctor 才能共用同一套平面。

// assembly 一次 Build 的可变状态（各步骤之间传递的产物）。
//
// 字段都是"上一步产生、后面的步骤消费"的事实：库句柄、资产、监听器、来源策略、控制器。
// 放在一个结构体里而不是闭包捕获局部变量，是为了让每个步骤都是**可单独阅读的方法**。
type assembly struct {
	cfg     config.Config
	sources config.Sources
	mode    string
	opts    Options

	// ——— 只构造、无 IO 的平台事实（Build 的前半段建好）———
	bus    *eventbus.Bus
	rconn  *runtimeconn.Plane
	planes *registry.Planes
	svc    *sessionruntime.Service
	orch   *sessionruntime.Orchestrator
	reg    *runtime.Registry
	// lifecycle 本次启停的声明序列（Build 的 Start / Close 的逆序 Stop）。
	lifecycle *registry.Sequence

	// ——— 步骤之间传递的产物 ———
	st          *store.Store
	attachStore *attachmentstore.Store
	sweeper     *attachmentstore.Sweeper
	assets      router.AssetInfo
	ln          net.Listener
	origin      *middleware.OriginPolicy
	assetWatch  *router.AssetWatcher
	// answererToken 是注入给 dsh 的 answerer 令牌（`PrepareRuntimeEnv` 生成并注入 dsh env，
	// 同一份值交到这里供 `/elicitations/ask` 的服务端强校验）。未启用时为空串（中间件 no-op）。
	answererToken string
	// authenticator 控制面认证验签器（决策 v38：ark-iam RP）。cfg.OIDCEnabled=true 时构造，
	// 否则 nil（桌面本地态降级，不挂鉴权中间件）。
	authenticator *authn.Authenticator
	// sloReceiver back-channel logout 接收端（决策 v38）。OIDCEnabled + 有持久层时构造。
	sloReceiver *slo.Receiver
	// sessions 集中会话登记表（决策 v38、设计 §C2）：sid → 该 sid 名下 WS 连接的撤销回调。
	// OIDCEnabled 时构造（即便 sloReceiver 因无持久层未挂，WS 也按 sid 登记，便于将来接入）。
	// WS 控制器注入它登记连接；SLO 接收端注入它的 RevokeBySID 做按 sid 断流。
	sessions    *sessions.Registry
	services    Services
	controllers router.Controllers
	engine      http.Handler

	// appSlotDispose 本次启动 app slot Reconcile 产出的**逆序撤销栈**（WP6）：进程关闭时执行。
	// nil = 未 reconcile 或无 slot（Dispose 空操作）。
	appSlotDispose func()

	// appHosts 本次启动为运行期应用包拉起的隔离子进程 Host（WP-C5）：进程关闭时逆序关闭。
	// 每包一个（崩溃隔离彻底）；空 = 无运行期包。
	appHosts []*apphost.Host

	// appLifecycle 运行期应用包的生命周期管理器（WP-C6）：承载 install/enable/disable/uninstall 的
	// 运行期起停 + RuntimeAppToolScope 解算。nil = 未启动该步（纯 A+Slot 部署或缺运行期能力）。
	appLifecycle *appLifecycle
}

// steps 声明启动序列（顺序即语义；关闭按它的逆序执行）。
func (as *assembly) steps() []registry.Step {
	return []registry.Step{
		{Name: "旧定义目录导入", Phase: registry.PhasePlatform, Timeout: 10 * time.Second, Start: as.startLegacyProviderImport},
		{Name: "凭据面", Phase: registry.PhasePlatform, Timeout: 10 * time.Second, Start: as.startCredentials},
		// 产品身份（部署级常量）：必须在**任何连接被拉起之前**把系统提示面装进启动参数。
		// 非 critical：交付失败只让模型的自述退回首轮块（`auto`），不该拒绝启动。
		{Name: "产品身份", Phase: registry.PhasePlatform, Timeout: 10 * time.Second, Start: as.startIdentity},
		{
			Name: "持久层打开", Phase: registry.PhasePersistence, Critical: true,
			Timeout: 30 * time.Second, Start: as.startStore, Stop: as.stopStore, StopTimeout: 10 * time.Second,
		},
		{Name: "旧密钥搬运", Phase: registry.PhasePersistence, Timeout: time.Minute, Start: as.startLegacySecretMigration},
		{Name: "持久层接线", Phase: registry.PhasePersistence, Timeout: 2 * time.Minute, Start: as.startStoreWiring},
		{Name: "启动导入", Phase: registry.PhasePersistence, Timeout: 2 * time.Minute, Start: as.startImports},
		{Name: "会话恢复", Phase: registry.PhasePersistence, Timeout: 2 * time.Minute, Start: as.startRestore},
		// 过程产物孤儿目录清理（非 critical）：删掉 `<cwd>/.scratch/` 下查无会话的残留；
		// 只动平台约定的 scratch 子树，绝不碰交付目录里的用户文件。失败仅 WARN。
		{Name: "scratch 孤儿清理", Phase: registry.PhasePersistence, Timeout: 30 * time.Second, Start: as.startScratchOrphanCleanup},
		{Name: "工作空间策略", Phase: registry.PhaseDomain, Critical: true, Start: as.startWorkspacePolicy},
		{Name: "默认工作空间", Phase: registry.PhaseDomain, Critical: true, Start: as.startDefaultWorkspace},
		{
			Name: "编排器", Phase: registry.PhaseDomain, Critical: true,
			Start: as.startOrchestrator, Stop: as.stopOrchestrator, StopTimeout: 30 * time.Second,
		},
		{Name: "子进程注册表", Phase: registry.PhaseDomain, Timeout: as.reapTimeout(), Start: as.startProcRegistry},
		{Name: "定义装载", Phase: registry.PhaseDomain, Critical: true, Timeout: 2 * time.Minute, Start: as.startDefinitions},
		// App Slot 运行时（WP6）：定义装载后把启用 app 的 slots Reconcile（依赖排序+失败隔离），
		// 得到逆序撤销栈。非 critical（单 slot 失败已在 Reconcile 内隔离，不阻塞启动）。
		{
			Name: "App Slot 运行时", Phase: registry.PhaseDomain,
			Start: as.startAppSlots, Stop: as.stopAppSlots, StopTimeout: 10 * time.Second,
		},
		// 应用生命周期管理器（WP-C6）：构造运行期包的生命周期端口 + RuntimeAppToolScope。
		// 非 critical（构造只做内存装配，不起 host；host 在 enable 时按需起）。须在「用例与控制器」前，
		// 因为 svcapp 构造时要注入该端口（services.go）。
		{
			Name: "应用生命周期", Phase: registry.PhaseDomain,
			Start: as.startAppLifecycle, Stop: as.stopAppLifecycle, StopTimeout: 10 * time.Second,
		},
		{Name: "权限记忆恢复", Phase: registry.PhaseDomain, Timeout: 30 * time.Second, Start: as.startPermissionMemories},
		{Name: "编排参数", Phase: registry.PhaseSettings, Start: as.startRuntimeSettings},
		{Name: "MCP 网关开关", Phase: registry.PhaseSettings, Start: as.startMcpGateway},
		{Name: "原生权限开关", Phase: registry.PhaseSettings, Start: as.startNativePermission},
		{Name: "空闲回收", Phase: registry.PhaseBackground, Start: as.startIdleReaper},
		{
			Name: "自动化调度", Phase: registry.PhaseBackground,
			Start: as.startAutomationScheduler, Stop: as.stopAutomationScheduler,
		},
		{
			Name: "附件孤儿清扫", Phase: registry.PhaseBackground,
			Start: as.startAttachmentSweeper, Stop: as.stopAttachmentSweeper,
		},
		{Name: "控制面认证", Phase: registry.PhaseDelivery, Critical: true, Timeout: 30 * time.Second, Start: as.startAuthn},
		{Name: "用例与控制器", Phase: registry.PhaseDelivery, Critical: true, Start: as.startControllers},
		{Name: "前端资产", Phase: registry.PhaseDelivery, Critical: true, Timeout: 10 * time.Second, Start: as.startAssets},
		{
			Name: "资产重建通知", Phase: registry.PhaseDelivery,
			Start: as.startAssetWatch, Stop: as.stopAssetWatch, StopTimeout: 5 * time.Second,
		},
		{Name: "监听绑定", Phase: registry.PhaseDelivery, Critical: true, Timeout: 10 * time.Second, Start: as.startListener},
		{Name: "路由", Phase: registry.PhaseDelivery, Critical: true, Timeout: 10 * time.Second, Start: as.startRouter},
	}
}

// reapTimeout 孤儿回收的单步预算：回收本身按 `ReapGrace` 等子进程退出，再留 30s 余量。
func (as *assembly) reapTimeout() time.Duration {
	if as.cfg.ReapGrace > 0 {
		return as.cfg.ReapGrace + 30*time.Second
	}
	return 30 * time.Second
}

// startLegacyProviderImport v19 的目录改名一次性导入（`agents/providers.json` →
// `providers/providers.json`）：必须在任何读 `ProviderDir` 的动作之前。只在默认目录上做
// （自定义 `MATE_PROVIDERS` 时静默返回），**不删旧文件**，新文件已存在就不动。
func (as *assembly) startLegacyProviderImport(ctx context.Context) error {
	cfg := as.cfg
	imported, warn, err := config.ImportLegacyProviderDir(cfg.ProviderDir, cfg.HomeDir)
	if err != nil {
		glog.Warnw(ctx, "serve: 导入旧定义目录失败（照常启动；自定义目录的用户请自行搬运 providers.json）",
			"err", err, "dir", cfg.ProviderDir)
		return nil
	}
	if imported {
		glog.Warnw(ctx, "serve: "+warn, "dir", cfg.ProviderDir)
	}
	return nil
}

// startCredentials 凭据面**先行装配**（v20，顺序敏感）：下面持久层的第一次 runtime 同步
// 就要读 provider 密钥，而"密钥从哪来"由这一层回答（四层回落的唯一实现）。
//
// 打开托管文档**不读内容**（权限过宽在读的那一刻硬失败），所以这里失败只可能来自"数据目录
// 解析不出来"；那时如实 WARN，并让解析退化成"只有库里的那一份可用"。
func (as *assembly) startCredentials(ctx context.Context) error {
	cfg := as.cfg
	cwd, _ := os.Getwd()
	// 凭据 cwd **显式登记**（不是让用到的每一处各自 `os.Getwd()`）：它要随网关条目交给网关
	// **子进程**，而网关的 cwd 是底座给的（会话工作区）——见 `mcp.GatewayCredCwdEnv`。
	as.planes.Credentials.SetCwd(cwd)
	layered, mirrorPath, err := mechanism.OpenCredentialSource(cfg.HomeDir, cwd)
	if err != nil {
		glog.Warnw(ctx, "serve: 凭据分层未装配（只有库里的那一份可用）", "err", err,
			"home", config.DisplayHome(cfg.HomeDir))
		return nil
	}
	as.planes.Credentials.SetLayered(layered)
	glog.Infow(ctx, "serve: 凭据面已装配（层序：继承环境 > 托管文档 > <cwd>/.env > <MATE_HOME>/.env）",
		"credentials", mirrorPath)
	return nil
}

// startStore 持久层装配（P1）：MATE_STORE=sqlite → SQLite（DB 为事实源，transcript 停写保留
// 只读）；=memory → 维持 transcript 落盘 + 启动回读；auto（默认）→ DB 文件已存在则 sqlite。
func (as *assembly) startStore(ctx context.Context) error {
	cfg := as.cfg
	switch as.mode {
	case config.StoreModeSQLite:
		// 配置目录化后 DB 路径可由文件指定，父目录未必存在：先补齐。
		if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fatalErr("serve: 创建 DB 目录 %s: %v", dir, err)
			}
		}
		opened, err := store.Open(cfg.DBPath, store.WithAttachmentBaseDir(filepath.Join(cfg.HomeDir, "attachments")))
		if err != nil {
			return fatalErr("serve: 打开持久层 %s: %v", cfg.DBPath, err)
		}
		as.st = opened
		// 附件字节存储（v32）：core_file_blob / core_file / core_file_upload 三表由 golib
		// filestore 建——这是本仓「不用 gorm AutoMigrate」纪律的**唯一显式例外**（事实源在
		// 组件里，已登记进 docs/agents/build-and-runtime.md）。在自管迁移（store.Open 里，
		// 含 v45/v46 的旧 filestore 表转换）之后调一次，幂等。
		if err := attachmentstore.Migrate(opened.DB()); err != nil {
			return fatalErr("serve: 建附件存储表（core_file*）: %v", err)
		}
		attachStore, err := attachmentstore.New(opened.DB(), attachmentstore.Options{
			BaseDir:        filepath.Join(cfg.HomeDir, "attachments"),
			MaxUploadBytes: cfg.AttachmentMaxBytes,
			SignSecret:     cfg.SignSecret,
			BaseURL:        cfg.PublicBaseURL,
		})
		if err != nil {
			return fatalErr("serve: 构造附件存储: %v", err)
		}
		as.attachStore = attachStore
		// 附件解析端口（v32）：持久层就绪后再接给会话服务（Build 阶段 Service 已构造，那时还没库）。
		as.svc.SetAttachmentResolver(as.facts().buildAttachmentResolver())
		// 定义目录**先行登记**（顺序敏感）：下面的装配期同步那一刻 `providerLocator` 已经要有
		// 确定值（否则报错文案指向空路径）。v20 起它与密钥无关。
		as.planes.Providers.SetProviderDir(cfg.ProviderDir)
	case config.StoreModeMemory, "":
		// 会话 wire transcript（~/.ark-mate/transcripts 或 MATE_TRANSCRIPTS）。
		as.svc.SessionPlane().SetTranscriptDir(cfg.TranscriptDir)
	default:
		// 不可达：internal/config 的 materialize 已按 ValidStoreModes 校验并把 auto 归一成空串。
		// 保留为内部错误（不是 usageErr——这不是用户输入错，是代码不一致）。
		return fatalErr("serve: 内部错误：持久层模式 %q 未被处理（配置层校验与装机层取值集合不一致）", as.mode)
	}
	return nil
}

// stopStore 关闭库句柄（启动失败回滚与正常退出共用）。
func (as *assembly) stopStore(context.Context) error {
	if as.st == nil {
		return nil
	}
	return as.st.Close()
}

// startLegacySecretMigration 旧密钥的一次性搬运（v20 迁移的第二步）：**必须在 EnableStore 之前**
// ——那一次同步就要读 provider 密钥，而此刻库里的密钥可能还只在旧密文里。
//
// 三条性质由 `store.ImportLegacyVault` 保证：幂等、单条失败进 Problems、**只读不删**。
// 日志只带引用与条数，**绝不含密钥值**。
func (as *assembly) startLegacySecretMigration(ctx context.Context) error {
	if as.st == nil {
		return nil
	}
	cfg := as.cfg
	anchor := doctorfacts.LegacySecretAnchor(cfg.HomeDir, cfg.ProviderDir)
	if anchor == "" {
		return nil
	}
	move, err := as.st.ImportLegacyVault(ctx, anchor)
	if err != nil {
		glog.Warnw(ctx, "serve: 旧密钥搬运未执行（库里的密钥不受影响；跑 `mate doctor` 看遗留物）",
			"err", err, "anchor", anchor)
		return nil
	}
	if move.Empty() {
		return nil
	}
	glog.Infow(ctx, "serve: 旧密钥搬运完成（只读不删；旧密文与主密钥仍在原处）",
		"ciphertexts", move.Ciphertexts, "provider_keys", move.ProviderKeys,
		"mcp_secrets", move.McpSecrets, "already_moved", move.AlreadyMoved)
	for _, p := range move.Problems {
		glog.Warnw(ctx, "serve: 有一条旧密钥没搬进库（其余照常；修好后重启即会重跑）",
			"ref", p.Ref, "reason", p.Reason)
	}
	return nil
}

// startStoreWiring 把库句柄接到所有持有它的部件，并做装配期同步。
//
// 实现只有 `sessionruntime.EnableStore` / `registry.Planes.EnableStore` 一份：**漏接任一个**的表现
// 都是静默的（该走库的走了文件、或反过来——定义只写进内存、凭据读不到库）。
func (as *assembly) startStoreWiring(ctx context.Context) error {
	if as.st == nil {
		return nil
	}
	as.svc.EnableStore(as.st)
	// v15 破坏性重建的**启动 WARN**（§8.5 R2，强制项）：升级既有库时静默清空会话历史是最坏的
	// 一种失败——用户只会觉得"我的会话没了"。所以这里必须说出来，并带上回退路径。
	if note := as.st.DestructiveRebuildNote(); note != "" {
		glog.Warnw(ctx, "serve: 数据模型 v15 已执行一次性破坏性重建（仅此一次，不构成先例）",
			"note", note, "backup", as.st.MigrationBackupPath())
	}
	return nil
}

// startImports 存量定义的一次性导入 + 托管镜像对账。
//
// 三个定义域**同一次触发、同一个理由**：v8/v10/v11 之后 DB 才是事实源，而存量定义还在目录里。
// 都必须发生在 loadDefinitions 之前——导入晚了这一轮启动的面就是空的。失败只 WARN 不阻断
// （"面为空"是可见的，而"起不来"是更坏的一种失败）。
func (as *assembly) startImports(ctx context.Context) error {
	if as.st == nil {
		return nil
	}
	cfg := as.cfg
	if imp, err := transfer.ImportCapabilityDir(ctx, as.st, cfg.CapabilityDir,
		transfer.DefinitionImportOptions{Auto: true}, nil); err != nil {
		glog.Warnw(ctx, "serve: 导入存量能力定义失败（能力面可能为空；可跑 `mate capability import` 重试）",
			"err", err, "dir", cfg.CapabilityDir)
	} else if !imp.Already && imp.Inserted+imp.Existing+imp.Invalid+imp.Tools > 0 {
		glog.Infow(ctx, "serve: 存量能力定义导入完成",
			"dir", imp.Dir, "skills", imp.Skills, "mcps", imp.Mcps,
			"inserted", imp.Inserted, "existing", imp.Existing,
			"invalid", imp.Invalid, "tools_files_skipped", imp.Tools)
	}
	if imp, err := transfer.ImportAutomationDir(ctx, as.st, cfg.AutomationDir,
		transfer.DefinitionImportOptions{Auto: true}, nil); err != nil {
		glog.Warnw(ctx, "serve: 导入存量 automation 定义失败（定时任务面可能为空；可跑 `mate automation import` 重试）",
			"err", err, "dir", cfg.AutomationDir)
	} else if !imp.Already && imp.Automations+imp.Inserted+imp.Existing+imp.Invalid > 0 {
		glog.Infow(ctx, "serve: 存量 automation 定义导入完成",
			"dir", imp.Dir, "automations", imp.Automations, "inserted", imp.Inserted,
			"existing", imp.Existing, "invalid", imp.Invalid)
	}
	// provider 档案一次性导入（v11）：幂等依据是**文件内容指纹**；迁移前备份
	// `providers.json.bak-v11`（全篇唯一不可逆动作——回退窗口在导入完成后关闭）。
	if imp, err := transfer.ImportProviderFile(ctx, as.st, cfg.ProviderDir,
		transfer.DefinitionImportOptions{Auto: true}, nil); err != nil {
		glog.Warnw(ctx, "serve: 导入存量 provider 档案失败（供应商面可能为空；可跑 `mate provider import` 重试）",
			"err", err, "dir", cfg.ProviderDir)
	} else if !imp.Already && imp.Providers+imp.Inserted+imp.Existing > 0 {
		glog.Infow(ctx, "serve: 存量 provider 档案导入完成",
			"dir", imp.Dir, "providers", imp.Providers, "inserted", imp.Inserted,
			"existing", imp.Existing, "backup", imp.Backup, "key_problems", len(imp.KeyProblems))
		for _, p := range imp.KeyProblems {
			glog.Warnw(ctx, "serve: 有密钥没搬进库（清单见上；档案里的明文不会再被读）", "item", p)
		}
	}
	// 托管镜像按库对账（v20）：**合并、非破坏**。失败只 WARN：镜像是可重建副本。
	if changed, err := as.planes.Credentials.SyncCredentialMirror(ctx, "serve 装配期"); err != nil {
		glog.Warnw(ctx, "serve: 托管凭据文档未能按库对账（库是权威，键不受影响；`mate doctor` 会列出差异）",
			"err", err, "path", credential.CredentialsPath(cfg.HomeDir))
	} else if changed > 0 {
		glog.Infow(ctx, "serve: 托管凭据文档已按库对账",
			"changed", changed, "path", credential.CredentialsPath(cfg.HomeDir))
	}
	return nil
}

// startRestore 从库恢复会话与历史（sqlite），并提示未迁移的 transcript。
func (as *assembly) startRestore(ctx context.Context) error {
	if as.st == nil {
		return nil
	}
	cfg := as.cfg
	sessions, events, err := as.svc.SessionPlane().Restore(ctx)
	if err != nil {
		glog.Warnw(ctx, "serve: 从持久层恢复失败", "err", err)
	}
	// transcript 未迁移提示：DB 为空但 transcript 目录有文件 → 提示先 `mate migrate`。
	if sessions == 0 && events == 0 {
		if files, gErr := filepath.Glob(filepath.Join(cfg.TranscriptDir, "*.jsonl")); gErr == nil && len(files) > 0 {
			fmt.Fprintf(os.Stderr, "serve: %s 下仍有 %d 个 transcript 未导入；运行 `mate migrate` 后重启即可在 sqlite 模式下看到旧会话\n", cfg.TranscriptDir, len(files))
		}
	}
	return nil
}

// startWorkspacePolicy 工作空间策略：未指定 cwd 的建会话请求落在**默认工作空间**；
// workspace_roots 非空时把显式 cwd、目录浏览与工作空间登记收在白名单内。
func (as *assembly) startWorkspacePolicy(ctx context.Context) error {
	cfg := as.cfg
	if err := as.planes.Workspaces.SetWorkspacePolicy(cfg.WorkspaceDir, cfg.WorkspaceRoots); err != nil {
		return usageErr("serve: 工作空间策略非法: %v", err)
	}
	return nil
}

// startDefaultWorkspace 默认工作空间的建立**必须在配置装载之后**（迁移里拿不到 workspace_dir）：
// 幂等，且只在登记表为空时创建——删掉它之后不再自动重建。
func (as *assembly) startDefaultWorkspace(ctx context.Context) error {
	if err := as.planes.Workspaces.EnsureDefaultWorkspace(); err != nil {
		return usageErr("serve: 建立默认工作空间失败: %v", err)
	}
	return nil
}

// startOrchestrator 构造编排器并回挂到 Service。
func (as *assembly) startOrchestrator(ctx context.Context) error {
	as.orch = sessionruntime.NewOrchestrator(as.svc, as.reg)
	// 附件目录**不**下发 `SessionOptions.AdditionalDirectories`（v32 附件链路，2026-11-02 实测更正）：
	// 读可达性探针（.dsh/docs/notes/2026-11-02-attachment-read-reachability-notes.md）实测表明
	// 模型用 read 能直接读到 `<MATE_HOME>/attachments` 下的绝对路径（无需提权、无白名单）——附件
	// 投递不依赖该字段。而 dsh 0.2.1-rc.5 对 ACP `session/new` 里出现的 `additionalDirectories`
	// **直接拒建会话**（`Invalid params: additionalDirectories is not supported`，40001，fatal），
	// 故带它即阻断性回归：任何会话都建不起来。两相权衡（可达→不需 / 带了就炸），结论是**不下发**。
	return nil
}

// stopOrchestrator 关闭全部连接并收尾 transcript（连接池的关闭含空闲回收停止与子进程回收）。
func (as *assembly) stopOrchestrator(context.Context) error {
	if as.orch == nil {
		return nil
	}
	as.orch.Close()
	return nil
}

// startProcRegistry 登记本 daemon 拉起的 runtime 子进程；启动时回收上一实例遗留的孤儿进程
// （daemon 被 SIGKILL/崩溃时子进程因独立进程组而存活）。
func (as *assembly) startProcRegistry(ctx context.Context) error {
	cfg := as.cfg
	p := cfg.ProcRegistryPath
	if p == "" {
		return nil
	}
	pr, err := procreg.Open(p)
	if err != nil {
		glog.Warnw(ctx, "serve: 打开进程注册表失败（孤儿回收已禁用）", "path", p, "err", err)
		return nil
	}
	as.rconn.SetProcRegistry(pr)
	rep, err := as.rconn.ReapOrphans(cfg.ReapGrace)
	if err != nil {
		glog.Warnw(ctx, "serve: 孤儿进程回收失败", "err", err)
		return nil
	}
	if rep.Total() > 0 {
		glog.Infow(ctx, "serve: 孤儿进程回收", "reaped", len(rep.Reaped),
			"cleaned", len(rep.Cleaned), "skipped", len(rep.Skipped), "registry", p)
	}
	return nil
}

// startDefinitions 装载定义并重校 skill 物化（配置即事实源的装载点；失败只告警不阻断）。
func (as *assembly) startDefinitions(ctx context.Context) error {
	return as.loadDefinitions(ctx, as.mode)
}

// startPermissionMemories 启动恢复会话级权限记忆（allow/reject 双侧、跨重启不丢）。
func (as *assembly) startPermissionMemories(ctx context.Context) error {
	if as.mode != config.StoreModeSQLite || as.orch == nil {
		return nil
	}
	if err := as.orch.RestoreMemoriesFromStore(ctx); err != nil {
		glog.Warnw(ctx, "serve: 恢复权限记忆失败", "err", err)
	}
	return nil
}

// startRuntimeSettings 编排参数（逐条保留原来的"0 = 用默认/关闭"语义）。
func (as *assembly) startRuntimeSettings(ctx context.Context) error {
	cfg := as.cfg
	if cfg.RunTimeout > 0 {
		as.orch.SetRunTimeout(cfg.RunTimeout)
	}
	// handoff memo 字符预算（P3 F3；MATE_HANDOFF_MAX_CHARS 覆盖，默认 6000）。
	as.orch.SetHandoffMaxChars(cfg.HandoffMaxChars)
	// 能力代际上限（M3-7；MATE_GENERATION_LIMIT，0 = 不限制）。
	// P4a 正文第五十四刀起连接池归执行面：装配层经**事实出口**直连池，不再经编排器转发。
	as.svc.RuntimePool().SetGenerationLimit(cfg.GenerationLimit)
	// 权限/elicitation 挂起超时（默认 30min）。
	as.orch.SetPermissionTimeout(cfg.PermissionTimeout)
	as.orch.SetElicitationTimeout(cfg.ElicitationTimeout)
	return nil
}

// startIdentity 产品身份：把构建期常量按模式作用后交付给构建期选定的底座。
//
// 三件事的顺序是语义的：
//  1. **先算模式**（`MATE_IDENTITY_MODE`）：它决定两个面（系统提示 / 首轮块）各要不要用；
//  2. **先把 Spec 落到平面**：交付失败时首轮块仍要能用——`auto` 的兜底正是这么工作的；
//  3. **再交付**：结论如实记录（失败不阻塞启动，但必须留痕，否则"模型还叫 coding agent"
//     会变成一条无从追查的现象）。
//
// 为什么它不是 critical：身份只影响"模型怎么自称"，不影响任何会话能不能跑。把它做成 critical
// 会让一次磁盘只读/权限异常把整个应用挡在门外——那是把产品面缺陷升级成可用性事故。
func (as *assembly) startIdentity(ctx context.Context) error {
	mode, err := pkgidentity.ParseMode(as.cfg.IdentityMode)
	if err != nil {
		// 配置层已校验过；走到这里说明装配绕过了校验 ⇒ fail-closed，不静默回落 auto
		// （回落会让"我以为关掉了身份"与"其实还在交付"长得一模一样）。
		return usageErr("serve: identity_mode: %v", err)
	}
	spec := mode.Apply(productidentity.Render())
	as.planes.Identity.SetSpec(spec)
	outcome, derr := as.planes.Identity.Deliver(ctx, spec)
	if derr != nil || outcome.Status == resource.StatusFailed {
		cause := ""
		if derr != nil {
			cause = derr.Error()
		}
		glog.Warnw(ctx, "serve: 产品身份的系统提示面未交付（模型的自述会退回首轮块或无名）",
			"mode", string(mode), "status", outcome.Status, "problems", strings.Join(outcome.Problems, "；"), "err", cause)
		if as.rconn != nil {
			ae := failure.NewError(failure.ClassService, "identity_patch_failed",
				"产品身份的系统提示面未交付（会话仍可用；模型的自述退回首轮块或无身份）："+
					strings.Join(outcome.Problems, "；"), nil)
			as.rconn.RecordRuntimeError("", ae, nil)
		}
		return nil
	}
	glog.Infow(ctx, "serve: 产品身份已装配",
		"mode", string(mode), "status", outcome.Status,
		"system_prompt", spec.UsesSystemPrompt(), "first_turn_block", spec.UsesUserContext())
	return nil
}

// startMcpGateway 平台侧 MCP 网关开关（M7-3）：默认 auto（开），只有显式 off 才回退到
// "远程直连注入"。
func (as *assembly) startMcpGateway(ctx context.Context) error {
	enabled := as.cfg.McpGatewayEnabled()
	as.planes.SetMcpGatewayEnabled(enabled)
	if !enabled {
		glog.Warnw(ctx, "serve: MATE_MCP_GATEWAY=off —— 远程 MCP 回到直连注入（按底座承载能力过滤）")
	}
	// 平台内置 MCP server（automation/material 工具面）注入开关：默认 auto（开），显式 off 才关。
	platformEnabled := as.cfg.PlatformMcpEnabled()
	as.planes.SetPlatformMcpEnabled(platformEnabled)
	if !platformEnabled {
		glog.Warnw(ctx, "serve: MATE_PLATFORM_MCP=off —— 平台内置 MCP server（automation/material）不注入会话")
	}
	return nil
}

// startNativePermission 原生权限映射（B5）：MATE_NATIVE_PERMISSION=off 时关闭（默认 auto）。
//
// v19 起平台**没有策略来源**（per-agent 默认权限策略随 agent 面撤销），这条开关因此不改变任何
// 注入结果。保留接线点而不是删掉它，是因为 `internal/config` 的键仍在（部署脚本会设它）：
// 静默失效比"读一次并如实说出当前没有策略来源"更糟。
func (as *assembly) startNativePermission(ctx context.Context) error {
	if as.cfg.NativePermission != config.NativePermissionOff {
		return nil
	}
	as.planes.SetNativePermission(false)
	glog.Infow(ctx, "serve: 原生权限映射已关闭（MATE_NATIVE_PERMISSION=off；当前平台无策略来源，该开关不改变注入结果）")
	return nil
}

// startIdleReaper 空闲回收（P2）：暖进程闲置超阈值自动停（MATE_IDLE_TIMEOUT，默认 5m；0 = 关闭）。
func (as *assembly) startIdleReaper(ctx context.Context) error {
	cfg := as.cfg
	as.svc.RuntimePool().StartIdleReaper(cfg.ReapInterval, cfg.IdleTimeout)
	return nil
}

// startAttachmentSweeper 附件孤儿清扫（v32）：扫 pending 超 TTL 的附件置 orphan 并删 blob。
// 只在 sqlite 模式（有库有附件面）启动；`MATE_ATTACHMENT_SWEEP=0` 关闭。
func (as *assembly) startAttachmentSweeper(ctx context.Context) error {
	if as.mode != config.StoreModeSQLite || as.st == nil || as.attachStore == nil {
		return nil
	}
	cfg := as.cfg
	as.sweeper = attachmentstore.NewSweeper(as.st, as.attachStore, cfg.AttachmentPendingTTL, cfg.AttachmentSweep)
	as.sweeper.Start(ctx)
	return nil
}

// stopAttachmentSweeper 停止清扫循环并等待退出。
func (as *assembly) stopAttachmentSweeper(context.Context) error {
	if as.sweeper != nil {
		as.sweeper.Stop()
	}
	return nil
}

// startAutomationScheduler M4-4 调度循环：`MATE_AUTOMATION_TICK=0` 关闭（装配期同步跑一次
// 启动恢复 pass）。**必须在定义装载之后**——pass 扫的是内存注册表。
func (as *assembly) startAutomationScheduler(ctx context.Context) error {
	as.planes.Automation.StartAutomationScheduler(as.cfg.AutomationTick)
	return nil
}

// stopAutomationScheduler 停止调度循环并等它退出（幂等）。
func (as *assembly) stopAutomationScheduler(context.Context) error {
	as.planes.Automation.StopAutomationScheduler()
	return nil
}

// startControllers 构造全部用例与控制器（**唯一装配点**），再交给路由。
//
// 顺序：用例 → 控制器。控制器只收 service 接口与（必要的）交付层设施（凭据/Origin 由
// `startRouter` 交给 router）。构造失败不会发生（构造函数只存字段），这里保持 error 签名
// 只为与 Step 的形状一致。
func (as *assembly) startControllers(context.Context) error {
	as.services = as.buildServices()
	as.controllers = as.buildControllers()
	return nil
}

// startAuthn 构造控制面认证事实（决策 v38）：验签器 + 集中会话登记表 + SLO 接收端。
//
// **必须在「用例与控制器」之前**（PhaseDelivery 内独立一步）：WS 控制器构造时要注入验签器与
// 集中会话登记表（按 sid 登记连接、SLO 按 sid 断流），所以这些事实得先于控制器就位——它们原先
// 在 startRouter 里构造，晚于控制器，接不上 WS。
//
// 控制面认证：enabled 时构造 Authenticator（启动期预取 JWKS，fail-closed：取不到 JWKS 直接报错，
// 不把服务放出去）。issuer/audience 已由 config 校验非空。
func (as *assembly) startAuthn(ctx context.Context) error {
	if !as.cfg.OIDCEnabled {
		return nil
	}
	auth, err := authn.New(ctx, authn.Options{
		Issuer:   as.cfg.OIDCIssuer,
		Audience: as.cfg.OIDCAudience,
	})
	if err != nil {
		return fmt.Errorf("构造控制面认证（ark-iam RP）失败: %w", err)
	}
	as.authenticator = auth
	// 集中会话登记表（设计 §C2）：WS 连接按 sid 登记、SLO 按 sid 断流。enabled 即建（即便下面 SLO
	// 因无持久层不挂，WS 也按 sid 登记，为将来接入留好数据面）。
	as.sessions = sessions.NewRegistry()
	// SLO 接收端（设计 §C2）：与验签器共享 JWKS；jti 落表（多副本去重，DM-5）需持久层。
	// 无持久层（memory 模式）→ 不挂 bc-logout（无法去重，宁可不开也不重复处理登出）。
	if as.st != nil {
		registry := as.sessions
		as.sloReceiver = slo.New(slo.Options{
			KeySource: auth.KeySource(),
			Issuer:    as.cfg.OIDCIssuer,
			ClientID:  as.cfg.OIDCAudience,
			JTIStore:  slo.NewDBJTIStore(as.st, nil),
			// Revoker 真接：按 sid 撤销该 sid 名下全部 WS 连接（断流即撤权，设计 §C2 行 428）。
			Revoker: slo.RevokerFrom(func(ctx context.Context, sid string) error {
				n, err := registry.RevokeBySID(ctx, sid)
				glog.Infow(ctx, "SLO 按 sid 撤销服务端会话", "sid", sid, "closed", n)
				return err
			}),
		})
	}
	return nil
}

// startRouter 用已绑定的监听器与已构造的控制器装配 HTTP 引擎（HTTP 服务由 app 壳启停）。
func (as *assembly) startRouter(ctx context.Context) error {
	var fileStore *filestore.Store
	if as.attachStore != nil {
		fileStore = as.attachStore.FileStore()
	}
	// 认证事实（验签器 / SLO 接收端）已在 startAuthn 构造好（须先于控制器，见该步注释）。
	as.engine = router.New(router.Deps{
		Controllers:   as.controllers,
		Web:           as.assets,
		AssetWatch:    as.assetWatch,
		Origin:        as.origin,
		FileStore:     fileStore,
		AnswererToken: as.answererToken,
		Authenticator: as.authenticator,
		SLOReceiver:   as.sloReceiver,
	})
	return nil
}

// listen 绑定监听地址（HTTP 服务归 app，但端口必须先定下来才能构造 Origin 矩阵）。
func listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	return ln, nil
}

// startAssets 资产层（M2-1）：资产来自调用方给的目录，没给即**拒绝启动**（退出码 3）。
// 放在监听之前：装错资产时不该先占住端口再报错。
func (as *assembly) startAssets(ctx context.Context) error {
	assets, err := router.ResolveAssets(as.cfg.WebDir)
	if err != nil {
		return assetErr("serve: %v", err)
	}
	as.assets = assets
	if assets.Has() {
		glog.Infow(ctx, "serve: 前端资产已就绪", "dir", assets.Path)
	}
	return nil
}

// startAssetWatch 开发期资产重建通知（P6-A）：**默认关闭**，只有显式给了正时长才起。
// 位置放在资产解析之后、监听之前：它盯的就是刚解析好的那份目录，而没有资产时不该起。
func (as *assembly) startAssetWatch(ctx context.Context) error {
	if !as.assets.Has() || as.cfg.AssetWatch <= 0 {
		return nil
	}
	as.assetWatch = router.NewAssetWatcher(as.assets, as.cfg.AssetWatch)
	as.assetWatch.Start(ctx)
	glog.Infow(ctx, "serve: 已开启开发期资产重建通知（P6-A）",
		"endpoint", router.AssetWatchPath, "interval", as.cfg.AssetWatch, "dir", as.assets.Path)
	return nil
}

// stopAssetWatch 停止资产目录轮询（幂等；不依赖 ctx 时序）。
func (as *assembly) stopAssetWatch(context.Context) error {
	if as.assetWatch != nil {
		as.assetWatch.Stop()
	}
	return nil
}

// startListener 绑定监听器，再用**实际监听地址**构造 Host 白名单 + Origin 矩阵。
//
// 顺序是被判据逼出来的：策略里"同源"的定义就是本进程的监听端口，而桌面态（`127.0.0.1:0`）
// 的端口由内核分配，只有 net.Listen 之后才存在——配置里的 `:0` 不是判据。
func (as *assembly) startListener(ctx context.Context) error {
	cfg := as.cfg
	ln, err := listen(cfg.Addr)
	if err != nil {
		return usageErr("serve: %v", err)
	}
	as.ln = ln
	// 宿主原生目录选择器的第一条判据就是"绑的是不是回环"，而真端口只有 Listen 之后才有。
	as.planes.Picker.SetBindAddr(ln.Addr().String())
	as.origin = middleware.NewOriginPolicy(ln.Addr().String(), cfg.AllowedOrigins)
	if as.origin.Enabled() {
		glog.Infow(ctx, "serve: 已启用回环 Host 白名单 + Origin 矩阵（M3-5）",
			"listen", ln.Addr().String(), "port", as.origin.Port(), "allowed_origins", len(cfg.AllowedOrigins))
		return nil
	}
	// 非回环监听的**明确放弃**，不是漏了：设计 §9.4 把 Host/Origin 白名单列为对外产品化缺的
	// 四件事之一，本期范围外；这里必须打 WARN——用户以为自己在对外服务却没有任何防护。
	glog.Warnw(ctx, "serve: 监听地址不是回环白名单主机（127.0.0.1/::1/localhost），Host 白名单 + Origin 矩阵**未启用**；"+
		"设计 §9.4 明确对外产品化所需的 Host/Origin 白名单不在本期范围，请自行用反向代理/防火墙收口",
		"listen", ln.Addr().String(), "allowed_origins", len(cfg.AllowedOrigins))
	return nil
}
