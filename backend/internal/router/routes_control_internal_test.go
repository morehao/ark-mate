package router

// 本文件补「tenants/switch 越权/候选租户」在**路由 + 准入中间件**层（`requireTenant`）的缺口。
//
// 背景：controller 层测试（ctrcontrol/tenants_switch_test.go）直接调 ctr.TenantsSwitch，绕过了路由上
// 的 authn 中间件与 requireTenant 中间件，因此**没覆盖**「令牌缺 tenant_id → 403
// control.tenant_scope_missing」这条越权/缺作用域分支（admission 判定原语的真实接线）。
//
// 这里用**白盒**（package router，可调未导出的 registerControl / requireTenant）装配真实
// authn 中间件 + 真 ctrcontrol，签真 RS256 令牌打 `/control/tenants/switch` 与 `/control/me`，验：
//   - 令牌带 tenant_id → 200，候选含当前租户、mode=oidc、回显目标租户；
//   - 令牌**缺** tenant_id → 403（requireTenant 拦），而非 500 或 200；
//   - `/control/me` 不要求 tenant → 缺 tenant_id 的令牌仍 200（+ 空 tenantId），证明 requireTenant 只
//     作用于需租户的接口组，没有误伤 /me；
//   - 无令牌 → 401（authn 中间件）。
import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/morehao/ark-iam/contract"
	"github.com/morehao/ark-iam/sdk/rp"
	"github.com/morehao/ark-mate/internal/controller/ctrcontrol"
	"github.com/morehao/ark-mate/internal/dto/dtoidentity"
	"github.com/morehao/ark-mate/internal/middleware/authn"
)

const (
	rcIssuer   = "http://localhost:8081/oidc"
	rcAudience = "ark_mate_web"
	rcKID      = "rc-key-1"
)

// newControlTestEngine 装一个只挂控制面路由的引擎（真 authn + 真 ctrcontrol，经 registerControl）。
// sloRcvr 传 nil（SLO 接收端另测；这里只验闸门/租户路由）。返回引擎与签令牌用的私钥。
func newControlTestEngine(t *testing.T) (*gin.Engine, *rsa.PrivateKey) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成密钥: %v", err)
	}
	auth, err := authn.New(context.Background(), authn.Options{
		Issuer:   rcIssuer,
		Audience: rcAudience,
		Keys:     rp.NewKeysFromSet(map[string]*rsa.PublicKey{rcKID: &priv.PublicKey}),
	})
	if err != nil {
		t.Fatalf("构造 authenticator: %v", err)
	}

	eng := gin.New()
	v1 := eng.Group("/v1/mate")
	registerControl(v1, ctrcontrol.NewControlCtr(nil), auth, nil)
	return eng, priv
}

// signRCToken 用给定私钥签一枚人令牌。tenantID/userID 可为空（空 tenant 用来验 requireTenant 的 403）。
func signRCToken(t *testing.T, priv *rsa.PrivateKey, tenantID, userID string) string {
	t.Helper()
	now := time.Now()
	claims := &contract.TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    rcIssuer,
			Audience:  jwt.ClaimStrings{rcAudience},
			Subject:   contract.BuildPersonSubject("p-rc"),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		},
		TenantID: tenantID, UserID: userID, ClientID: rcAudience, PersonIDClaim: "p-rc",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = rcKID
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("签发: %v", err)
	}
	return signed
}

// doControl 打一个控制面请求（带/不带 Bearer），返回 recorder。
func doControl(eng *gin.Engine, method, path, token, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	eng.ServeHTTP(w, r)
	return w
}

// TestControl_TenantsSwitch_RouteWithTenant 路由级：带 tenant_id 的令牌 → 200，候选=当前租户。
func TestControl_TenantsSwitch_RouteWithTenant(t *testing.T) {
	eng, priv := newControlTestEngine(t)
	token := signRCToken(t, priv, "t-rc", "u-rc")

	w := doControl(eng, http.MethodPost, "/v1/mate/control/tenants/switch", token, `{"tenantId":"t-other"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("带 tenant 应 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Code int                           `json:"code"`
		Data dtoidentity.TenantsSwitchResp `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if env.Data.Mode != "oidc" {
		t.Fatalf("mode 应 oidc，得到 %q", env.Data.Mode)
	}
	if env.Data.CurrentTenantID != "t-rc" {
		t.Fatalf("currentTenantId 应 t-rc，得到 %q", env.Data.CurrentTenantID)
	}
	if env.Data.RequestedTenantID != "t-other" {
		t.Fatalf("requestedTenantId 应回显 t-other，得到 %q", env.Data.RequestedTenantID)
	}
	if len(env.Data.Tenants) != 1 || env.Data.Tenants[0].TenantID != "t-rc" {
		t.Fatalf("骨架期候选应含当前租户 t-rc：%+v", env.Data.Tenants)
	}
}

// TestControl_TenantsSwitch_MissingTenantForbidden 路由级越权/缺作用域：令牌**无** tenant_id →
// requireTenant 拦成 403（control.tenant_scope_missing），不是 500/200。
func TestControl_TenantsSwitch_MissingTenantForbidden(t *testing.T) {
	eng, priv := newControlTestEngine(t)
	token := signRCToken(t, priv, "", "u-rc") // 无 tenant_id

	w := doControl(eng, http.MethodPost, "/v1/mate/control/tenants/switch", token, "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("缺 tenant_id 应 403，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Code == 0 {
		t.Fatalf("403 应带非 0 业务码，得到 %+v", env)
	}
}

// TestControl_Me_DoesNotRequireTenant /control/me 不要求 tenant：缺 tenant_id 的令牌仍 200（空 tenantId），
// 证明 requireTenant 只挂在需租户子组、没误伤 /me。
func TestControl_Me_DoesNotRequireTenant(t *testing.T) {
	eng, priv := newControlTestEngine(t)
	token := signRCToken(t, priv, "", "u-rc")

	w := doControl(eng, http.MethodGet, "/v1/mate/control/me", token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/me 不要求 tenant，应 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Data dtoidentity.MeResp `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if env.Data.UserID != "u-rc" {
		t.Fatalf("userId 应 u-rc，得到 %q", env.Data.UserID)
	}
	if env.Data.TenantID != "" {
		t.Fatalf("无 tenant_id 的令牌应投影空 tenantId，得到 %q", env.Data.TenantID)
	}
}

// TestControl_NoTokenUnauthorized 无令牌 → authn 中间件 401（both /me and /tenants/switch）。
func TestControl_NoTokenUnauthorized(t *testing.T) {
	eng, _ := newControlTestEngine(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/mate/control/me"},
		{http.MethodPost, "/v1/mate/control/tenants/switch"},
	} {
		w := doControl(eng, tc.method, tc.path, "", "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 无令牌应 401，得到 %d", tc.method, tc.path, w.Code)
		}
	}
}
