//go:build integration

// 真 ark-iam 集成测试（build tag：integration；**默认不参与 CI/常规 go test**）。
//
// 目的：把 task-1 的 fixtures（见 .dsh/docs/notes/2026-12-14-saas-iam-fixtures-notes.md）固化成一枚
// **可复跑的自动化用例**——不再是手工 curl，而是真网络 JWKS 验签 + 真 ctrcontrol 投影的端到端断言。
//
// 为什么隔离：它依赖**外部** ark-iam（对 app/client/测试用户做真人登录后拿到的 access_token），
// 网络、账号、令牌时效都不稳定，绝不该卡 CI。故用 `//go:build integration` 双隔离：默认不编译进
// 测试二进制；显式 `-tags integration` 且补齐环境变量后才真正执行，否则 t.Skip。
//
// 运行（宿主机可达 iam.nohowlab.top 时）：
//
//	# 1) 取真实令牌（task-1 一键脚本）
//	TOKEN=$(ssh tencent_218 'bash /opt/ark-iam/backup/ark_mate_fixtures/get_ark_mate_token.sh')
//	# 2)（可选）取一枚真实 logout_token（task-2 的铸造脚本）
//	LT=$(ssh tencent_218 'python3 /opt/ark-iam/backup/ark_mate_fixtures/mint_logout_token.py')
//	# 3) 跑（GOCACHE 指到工作区避免沙箱拒 $HOME/Library/Caches）
//	cd backend
//	GOCACHE=$PWD/../.dsh/tmp/gocache \
//	MATE_OIDC_ISSUER=https://iam.nohowlab.top/oidc \
//	MATE_OIDC_AUDIENCE=ark_mate_web \
//	MATE_IT_ACCESS_TOKEN="$TOKEN" \
//	go test -tags integration -run TestIntegration_RealArkIAM -v ./internal/middleware/authn/
//
// 缺失环境变量时整例 Skip（不失败），保证「误跑」也不会红。
package authn_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/morehao/ark-mate/internal/controller/ctrcontrol"
	"github.com/morehao/ark-mate/internal/middleware/authn"
)

// TestIntegration_RealArkIAM 真 ark-iam 端到端：真 JWKS 验签 → authn 中间件 → /control/me 投影。
//
// 断言生产链路：取到真 token 后，走与生产**同一条**中间件装配（authn.Middleware），/control/me 必须
// 200 且投影出与令牌 claim 一致的非空 userId/tenantId/clientId，isMachine=false；不带令牌 401。
func TestIntegration_RealArkIAM(t *testing.T) {
	issuer := os.Getenv("MATE_OIDC_ISSUER")
	audience := os.Getenv("MATE_OIDC_AUDIENCE")
	token := os.Getenv("MATE_IT_ACCESS_TOKEN")
	if issuer == "" || audience == "" || token == "" {
		t.Skip("跳过真栈集成：需 MATE_OIDC_ISSUER / MATE_OIDC_AUDIENCE / MATE_IT_ACCESS_TOKEN")
	}

	gin.SetMode(gin.TestMode)
	ctx := context.Background()

	// 真验签器：不注入公钥（Keys=nil），走 issuer 的网络 discovery 预取 JWKS——与生产一致。
	auth, err := authn.New(ctx, authn.Options{Issuer: issuer, Audience: audience})
	if err != nil {
		t.Fatalf("构造真 authenticator（含 JWKS 预取）失败：%v", err)
	}
	defer auth.Close()

	ctr := ctrcontrol.NewControlCtr(nil) // 纯投影，不接持久层（落库另由 task-2 验过）
	eng := gin.New()
	g := eng.Group("/v1/mate/control", auth.Middleware())
	g.GET("/me", ctr.Me)

	// 1) 带真实令牌 → 200 + 投影。
	req := httptest.NewRequest(http.MethodGet, "/v1/mate/control/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	eng.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("带真实令牌应 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			PersonID  string `json:"personId"`
			UserID    string `json:"userId"`
			TenantID  string `json:"tenantId"`
			ClientID  string `json:"clientId"`
			IsMachine bool   `json:"isMachine"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应：%v", err)
	}
	if env.Data.UserID == "" || env.Data.TenantID == "" {
		t.Fatalf("投影应有非空 userId/tenantId：%+v", env.Data)
	}
	if env.Data.ClientID != audience {
		t.Fatalf("clientId 应等于 audience %q，得到 %q", audience, env.Data.ClientID)
	}
	if env.Data.IsMachine {
		t.Fatalf("自然人令牌 isMachine 应为 false：%+v", env.Data)
	}
	t.Logf("真栈投影 OK：personId=%s userId=%s tenantId=%s clientId=%s",
		env.Data.PersonID, env.Data.UserID, env.Data.TenantID, env.Data.ClientID)

	// 2) 无令牌 → 401（authn 中间件 fail-closed）。
	w2 := httptest.NewRecorder()
	eng.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/v1/mate/control/me", nil))
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，得到 %d", w2.Code)
	}

	// 3) 篡改签名 → 401（验签严格）。
	tampered := token
	if len(tampered) > 4 {
		tampered = tampered[:len(tampered)-4] + "xxxx"
	}
	req3 := httptest.NewRequest(http.MethodGet, "/v1/mate/control/me", nil)
	req3.Header.Set("Authorization", "Bearer "+tampered)
	w3 := httptest.NewRecorder()
	eng.ServeHTTP(w3, req3)
	if w3.Code != http.StatusUnauthorized {
		t.Fatalf("篡改签名应 401，得到 %d（body=%s）", w3.Code, w3.Body.String())
	}
}
