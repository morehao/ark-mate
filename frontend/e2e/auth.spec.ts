import { test, expect, type Page, type Route } from '@playwright/test'

/**
 * 认证门禁 e2e（决策 v38）：纯 mock，验「功能 e2e 缺口」里的前端门禁两端。
 *
 * 这是 L4（Playwright 纯 mock，复用系统 Chrome），不是真栈——真 ark-iam 的登录/续期/back-channel
 * logout 归 task-2 的真栈验证与后端集成测试。这里只验前端**装配路径**：
 *
 *  - enabled=false（桌面本地态）：不跳登录、直进界面；左栏 footer 无「登出/租户切换」账号区；
 *    发往 `/v1/mate` 的请求**不带** `Authorization: Bearer`。
 *  - enabled=true 未认证：读 `/meta.auth.enabled=true` 后触发 `signinRedirect()`——会先取
 *    `{issuer}/.well-known/openid-configuration`，再跳 `authorization_endpoint`。断言发生跳转意图
 *    （或停在 `FullPageSpinner` 的「正在加载 IAM 平台…」）。
 *  - enabled=true 已认证（TokenBridge）：预置 sessionStorage 里的 oidc user，断言左栏出现账号区
 *    （登出按钮），且后续 `/v1/mate` 请求带上 `Authorization: Bearer <token>`（token 由登录门禁
 *    经 `setAccessTokenProvider` 注入 api 拦截器）。
 *
 * 关于 mock 的 oidc 会话：门禁用 `@morehao/ark-iam-react`（内部 oidc-client-ts +
 * react-oidc-context）。oidc-client-ts 的用户存储键是 `oidc.user:{authority}:{client_id}`，落在
 * sessionStorage（SDK 显式 `WebStorageStateStore({store: sessionStorage})`）。已认证态就是往这个键
 * 塞一条未过期的 user JSON——`getUser()` 读它即 `isAuthenticated=true`，无需真 OP。
 */

/** 测试用 issuer / clientId：任意合法 URL 即可，discovery 由 route 拦。 */
const ISSUER = 'https://iam.mock.test/oidc'
const CLIENT_ID = 'ark_mate_web'
/** 预置在 sessionStorage 的 access token（只要非空即可，前端不验签）。 */
const SEEDED_ACCESS_TOKEN = 'seeded-access-token-abc.def.ghi'

/** 记录所有 `/v1/mate/**` 请求的 Authorization 头，供断言「带/不带 Bearer」。 */
interface CapturedReq {
  path: string
  authorization: string | null
}

/**
 * 通用后端 mock：`/v1/mate/**` 返回固定信封，够应用进入稳定态即可（照抄 smoke.spec 手法）。
 * `opts.auth` 决定 `/meta.auth` 的形状；`opts.captured` 收集请求头。
 */
async function mockBackend(
  page: Page,
  opts: {
    auth: { enabled: boolean; issuer: string; clientId: string }
    captured?: CapturedReq[]
  },
) {
  const { auth, captured } = opts

  await page.route('**/v1/mate/**', async (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname.replace(/^\/v1\/mate/, '')
    // 在 route 里读一次 header（此时请求还没发出，headers 已就位）。
    captured?.push({ path, authorization: req.headers()['authorization'] ?? null })
    const ok = (data: unknown) => route.fulfill({ json: { code: 0, data } })

    if (path === '/meta') {
      // webBuildId:null → 版本闸门「无法判定」放行（与 smoke.spec 一致）。
      return ok({
        runtime: 'dsh',
        webBuildId: null,
        payloads: [],
        auth,
      })
    }
    if (path === '/capabilities') return ok({ capabilities: [], entries: {} })
    if (path === '/sessions') return ok([])
    if (path === '/workspaces') return ok({ items: [], writable: false })
    if (path === '/runtime/diagnostics') return ok({})
    if (path.startsWith('/experts')) return ok([])
    if (path.startsWith('/skills')) return ok([])
    if (path.startsWith('/mcps')) return ok([])
    if (path === '/market') return ok([])
    if (path === '/apps') return ok([])
    if (path.startsWith('/models')) return ok({ models: [] })
    return ok(null)
  })

  // WS 事件流：挡掉，避免静态服务上变成 200 刷握手噪音。
  await page.route('**/v1/mate/ws/**', async (route) => route.abort())

  // ark-iam SDK 的前端 API 走 `/v1/auth/**`（非 `/v1/mate`）：租户列表等。未 mock 会 toast 告警
  // （非致命），这里给最小响应，让账号区稳定渲染。
  await page.route('**/v1/auth/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/me/tenants')) {
      return route.fulfill({ json: { code: 0, data: { list: [] } } })
    }
    return route.fulfill({ json: { code: 0, data: null } })
  })
}

/** 一个满足 oidc-client-ts `User.fromStorageString` 的 user JSON（未过期）。 */
function seededUser(): string {
  return JSON.stringify({
    access_token: SEEDED_ACCESS_TOKEN,
    // id_token 留空：filterProtocolClaims 只在有 id_token 时校验；此处只需 access_token + 未过期。
    id_token: '',
    token_type: 'Bearer',
    scope: 'openid profile email offline_access',
    profile: { sub: 'user_test', name: '测试用户', tenant_id: 't_demo' },
    // 未来时间戳（秒）→ expired=false。
    expires_at: Math.floor(Date.now() / 1000) + 3600,
  })
}

/** 生成 discovery 文档：只需 authorization_endpoint（signinRedirect 必读）+ 若干常规端点。 */
function discoveryDoc(): Record<string, unknown> {
  return {
    issuer: ISSUER,
    authorization_endpoint: `${ISSUER}/authorize`,
    token_endpoint: `${ISSUER}/token`,
    userinfo_endpoint: `${ISSUER}/userinfo`,
    jwks_uri: `${ISSUER}/keys`,
    end_session_endpoint: `${ISSUER}/logout`,
    response_types_supported: ['code'],
    subject_types_supported: ['public'],
    id_token_signing_alg_values_supported: ['RS256'],
    scopes_supported: ['openid', 'profile', 'email', 'offline_access'],
  }
}

// ---------------------------------------------------------------------------
// enabled=false：桌面本地态降级——不门禁、直进界面、无账号区、不带 Bearer
// ---------------------------------------------------------------------------
test.describe('认证门禁 · enabled=false（桌面本地态）', () => {
  test('不跳登录直进界面、左栏无登出/租户切换、请求不带 Bearer', async ({ page }) => {
    const captured: CapturedReq[] = []
    await mockBackend(page, {
      auth: { enabled: false, issuer: '', clientId: '' },
      captured,
    })

    const pageErrors: string[] = []
    page.on('pageerror', (e) => pageErrors.push(String(e)))

    await page.goto('/')

    // 1) 直进界面：左栏导航可见、底部状态条出现（证明界面挂起来了，没被登录门禁挡住）。
    const rail = page.locator('aside[aria-label="主导航"]')
    await expect(rail).toBeVisible()
    await expect(rail.getByText('资料库', { exact: true }).first()).toBeVisible()
    await expect(page.getByText(/未连接|连接中|已连接|断开/).first()).toBeVisible()

    // 2) 没发生跳登录：应用默认路由把根路径落到 /sessions（或保持根），**不**跳 OP/authorize、
    //    也不进 /auth/callback。
    await expect(page).toHaveURL(/127\.0\.0\.1:4173\/(sessions)?$/)
    expect(page.url()).not.toContain('authorize')
    expect(page.url()).not.toContain('/auth/callback')

    // 3) 左栏 footer 无账号区（登出 / 租户切换只在认证启用时挂载）。
    await expect(page.locator('.fg-authfoot')).toHaveCount(0)
    await expect(page.getByRole('button', { name: '退出登录' })).toHaveCount(0)
    await expect(page.locator('.fg-authfoot-tenant')).toHaveCount(0)

    // 4) 发往 /v1/mate 的请求都不带 Authorization（本地态 accessTokenProvider 未注入）。
    //    等首屏数据请求落地：至少 /meta 已被记录。
    await expect.poll(() => captured.some((c) => c.path === '/meta')).toBeTruthy()
    const withAuth = captured.filter((c) => c.authorization)
    expect(withAuth, `不应有带 Authorization 的请求，实际：${JSON.stringify(withAuth)}`).toHaveLength(0)

    // 5) 无运行时异常（对齐 testing.md §4：别只看 innerHTML，抓 pageerror）。
    expect(pageErrors, `页面运行时异常：${pageErrors.join('\n')}`).toEqual([])
  })
})

// ---------------------------------------------------------------------------
// enabled=true 未认证：读 /meta.auth → signinRedirect 跳 OP（先 discovery 再 authorize）
// ---------------------------------------------------------------------------
test.describe('认证门禁 · enabled=true 未认证', () => {
  test('触发跳登录意图（discovery + 跳 authorize 或停在加载 spinner）', async ({ page }) => {
    const captured: CapturedReq[] = []
    await mockBackend(page, {
      auth: { enabled: true, issuer: ISSUER, clientId: CLIENT_ID },
      captured,
    })

    // discovery（oidc-client-ts 的 metadata 请求）：返回带 authorization_endpoint 的文档。
    let discoveryHit = 0
    await page.route(`${ISSUER}/.well-known/openid-configuration`, async (route: Route) => {
      discoveryHit += 1
      await route.fulfill({ json: discoveryDoc() })
    })
    // 跳转目标 authorize：拦下真实导航，记录发生跳转（不真去 OP）。
    let authorizeUrl = ''
    await page.route(`${ISSUER}/authorize**`, async (route: Route) => {
      authorizeUrl = route.request().url()
      // 用一张最小页兜住，避免真的把浏览器带去外网；导航已完成，能证明「跳登录意图」。
      await route.fulfill({
        status: 200,
        contentType: 'text/html; charset=utf-8',
        body: '<!doctype html><title>OP authorize (mock)</title>登录中…',
      })
    })

    await page.goto('/')

    // 断言跳登录意图：要么已经跳到 authorize（URL 含 client_id / response_type=code / PKCE），
    // 要么至少发起了 discovery 并停在 FullPageSpinner（「正在加载 IAM 平台…」）。
    // 两者都可能因时序出现，用一个 waitFor 收口到「authorize 已发生」。
    await expect
      .poll(() => authorizeUrl, { timeout: 15_000, message: '未观察到跳转 authorize' })
      .toContain('/authorize')

    // discovery 确实被请求过（oidc metadata）。
    expect(discoveryHit, '应请求过 discovery（.well-known/openid-configuration）').toBeGreaterThan(0)

    // 跳转 URL 形状：PKCE public client（response_type=code + code_challenge）跳到 authorize。
    const u = new URL(authorizeUrl)
    expect(u.searchParams.get('client_id')).toBe(CLIENT_ID)
    expect(u.searchParams.get('response_type')).toBe('code')
    expect(u.searchParams.get('code_challenge_method')).toBe('S256')
    expect(u.searchParams.get('code_challenge')).toBeTruthy()
    // redirect_uri 是门禁配的 /auth/callback（同源 4173）。
    expect(u.searchParams.get('redirect_uri')).toContain('/auth/callback')

    // 未认证阶段界面不会渲染主界面（没有左栏、没有账号区）——此时要么 spinner、要么已跳走。
    await expect(page.locator('.fg-authfoot')).toHaveCount(0)
    // 业务请求（/v1/mate 首屏数据）此时若已发出，也不该带 Bearer（门禁拦截了主界面挂载）。
    const withAuth = captured.filter((c) => c.authorization)
    expect(withAuth, `未认证阶段不应有带 Bearer 的业务请求：${JSON.stringify(withAuth)}`).toHaveLength(0)
  })
})

// ---------------------------------------------------------------------------
// enabled=true 已认证：TokenBridge 把 access_token 注入 api → 请求带 Bearer + 账号区出现
//
// 历史背景：曾因 `bootstrap.tsx` 与 `createAuthProvider()` 各包一层 `<BrowserRouter>`，已认证时
// 抛「Router inside another Router」整屏白屏。已修复：路由收口到 `AuthGate`（enabled=false 由它
// 包唯一一层 BrowserRouter；enabled=true 由 SDK AuthProvider 自带，本组件不再叠加）。本用例即
// 该缺陷的回归守卫——真 SaaS 登录成功后应正常渲染，不得白屏。
// ---------------------------------------------------------------------------
test.describe('认证门禁 · enabled=true 已认证（TokenBridge）', () => {
  test('左栏出现登出账号区，且 /v1/mate 请求带 Bearer', async ({ page }) => {
    const captured: CapturedReq[] = []
    await mockBackend(page, {
      auth: { enabled: true, issuer: ISSUER, clientId: CLIENT_ID },
      captured,
    })

    // discovery 仍需 mock（oidc-client-ts 在已认证时也可能取 metadata 做校验/续期占位）。
    await page.route(`${ISSUER}/.well-known/openid-configuration`, async (route: Route) => {
      await route.fulfill({ json: discoveryDoc() })
    })
    // 往 sessionStorage 预置一条未过期的 oidc user（键格式 = oidc.user:{authority}:{client_id}）。
    // 用字符串字面量注入，避免 addInitScript 的元组参数序列化问题。
    await page.addInitScript(
      `window.sessionStorage.setItem(${JSON.stringify(`oidc.user:${ISSUER}:${CLIENT_ID}`)}, ${JSON.stringify(seededUser())})`,
    )

    const pageErrors: string[] = []
    page.on('pageerror', (e) => pageErrors.push(String(e)))

    await page.goto('/')

    // 1) 已认证 → 门禁放行，主界面挂起来（不再因嵌套 Router 白屏）。
    const rail = page.locator('aside[aria-label="主导航"]')
    await expect(rail).toBeVisible()

    // 2) 左栏 footer 出现账号区（登出按钮，aria-label「退出登录」）。
    await expect(page.locator('.fg-authfoot')).toBeVisible()
    await expect(page.getByRole('button', { name: '退出登录' })).toBeVisible()
    await expect(page.locator('.fg-authfoot-user')).toContainText('测试用户')

    // 3) TokenBridge 已注入 token → 业务请求带 Authorization: Bearer <seed token>。
    await expect
      .poll(() => captured.find((c) => c.path === '/meta' && c.authorization), {
        timeout: 10_000,
        message: '/meta 请求未带上 Authorization',
      })
      .toBeTruthy()
    const authedReqs = captured.filter((c) => c.authorization)
    expect(authedReqs.length).toBeGreaterThan(0)
    for (const req of authedReqs) {
      expect(req.authorization).toBe(`Bearer ${SEEDED_ACCESS_TOKEN}`)
    }

    // 4) 无运行时异常（尤其不得再出现嵌套 Router 报错）。
    expect(pageErrors, `页面运行时异常：${pageErrors.join('\n')}`).toEqual([])
  })

  // 回归守卫：已认证渲染**不得**出现嵌套 Router 报错（历史缺陷的窄断言，修好后长期钉住）。
  test('（回归）已认证渲染不出现嵌套 Router 报错', async ({ page }) => {
    const pageErrors: string[] = []
    page.on('pageerror', (e) => pageErrors.push(String(e)))

    await mockBackend(page, {
      auth: { enabled: true, issuer: ISSUER, clientId: CLIENT_ID },
    })
    await page.route(`${ISSUER}/.well-known/openid-configuration`, async (route: Route) => {
      await route.fulfill({ json: discoveryDoc() })
    })
    await page.addInitScript(
      `window.sessionStorage.setItem(${JSON.stringify(`oidc.user:${ISSUER}:${CLIENT_ID}`)}, ${JSON.stringify(seededUser())})`,
    )

    await page.goto('/')
    // 主界面应正常挂起。
    await expect(page.locator('aside[aria-label="主导航"]')).toBeVisible()
    // 且全程无「Router inside another Router」报错。
    expect(
      pageErrors.some((e) => /Router.*inside another <Router>/.test(e)),
      `命中嵌套 Router 报错：${pageErrors.join('\n')}`,
    ).toBe(false)
  })
})
