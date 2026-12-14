package ctrws_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/morehao/ark-iam/contract"
	"github.com/morehao/ark-iam/sdk/rp"
	"github.com/morehao/ark-mate/internal/control/sessions"
	"github.com/morehao/ark-mate/internal/control/slo"
	"github.com/morehao/ark-mate/internal/core/eventbus"
)

// 本文件补「SLO 真撤销 WS 连接」的**端到端**缺口：
//
// 已有覆盖各自截了一段，但没串起来：
//   - control/slo/slo_test.go：out_token→Handle 走通，但用**假 revoker**（只记 sid，不碰 WS）；
//   - controller/ctrws/ws_revoke_test.go：直接调 registry.RevokeBySID→WS 关，但**没经 slo.Receiver**。
//
// 这里把两段接上：真实 RS256 logout_token → slo.Receiver.Handle（验签+jti 去重）→
// 装配根同款 svc.RevokerFrom(registry.RevokeBySID) → 该 sid 名下真实 WS 连接被服务端关闭，且他
// sid 连接不受影响、重复投递幂等不再触发撤销。这正是生产 assembly.go 里 SLO 接收端与
// sessions.Registry 的接线形态（assembly.go:registry.RevokeBySID 注入 slo.RevokerFrom）。

const (
	sloWSIssuer   = "http://localhost:8081/oidc"
	sloWSClient   = "ark_mate_web"
	sloWSKID      = "slo-ws-key-1"
	sloWSPersonID = "p-slo-ws"
)

// signSLOLogoutTokenRS256 按 OIDC Back-Channel Logout 1.0 §2.6 签一枚合法 logout_token
// （与 control/slo/slo_test.go 同形；跨测试包不能直接复用其 helper，故本地再放一份）。
func signSLOLogoutTokenRS256(t *testing.T, priv *rsa.PrivateKey, jti, sid string) string {
	t.Helper()
	now := time.Now()
	claims := &contract.LogoutTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    sloWSIssuer,
			Audience:  jwt.ClaimStrings{sloWSClient},
			Subject:   contract.BuildPersonSubject(sloWSPersonID),
			ID:        jti,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		},
		SessionID: sid,
		Events:    map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = sloWSKID
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("签 logout_token: %v", err)
	}
	return signed
}

// TestSLO_BackChannelLogoutClosesWSConnection 真栈串联：
// 已登记两条 WS 连接（sid-A / sid-B）→ 收到 sid-A 的 back-channel logout_token →
// slo.Receiver 验签通过 → 经 registry 撤销 → sid-A 连接被服务端关闭、sid-B 仍可 ping；
// 重复投递同一 logout_token 幂等（不再次撤销）。
func TestSLO_BackChannelLogoutClosesWSConnection(t *testing.T) {
	bus := eventbus.New()
	reg := sessions.NewRegistry()
	eng := newRevokeEngine(bus, reg) // 复用 ws_revoke_test.go 的装配（VerifySession + Sessions 登记）

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成密钥: %v", err)
	}

	// 计数被撤销的 sid（叠加一层观测，不改变真实行为）。
	var revokedSIDs []string
	rcvr := slo.New(slo.Options{
		KeySource: rp.NewKeysFromSet(map[string]*rsa.PublicKey{sloWSKID: &priv.PublicKey}),
		Issuer:    sloWSIssuer,
		ClientID:  sloWSClient,
		Revoker: slo.RevokerFrom(func(ctx context.Context, sid string) error {
			revokedSIDs = append(revokedSIDs, sid)
			// 生产装配同款：按 sid 撤销本进程登记的全部 WS 连接。
			_, rerr := reg.RevokeBySID(ctx, sid)
			return rerr
		}),
	})

	// 拨两条连接（access_token 直接当 sid）。
	cA := dialWSWithToken(t, eng, "sid-A")
	cB := dialWSWithToken(t, eng, "sid-B")
	wsWrite(t, cA, map[string]any{"action": "attach"})
	wsWrite(t, cB, map[string]any{"action": "attach"})

	// 等两条都完成登记（握手异步）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if reg.ActiveCount("sid-A") == 1 && reg.ActiveCount("sid-B") == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reg.ActiveCount("sid-A") != 1 || reg.ActiveCount("sid-B") != 1 {
		t.Fatalf("应各登记 1 条：A=%d B=%d", reg.ActiveCount("sid-A"), reg.ActiveCount("sid-B"))
	}

	// 投递 sid-A 的 back-channel logout_token（真验签路径）。
	token := signSLOLogoutTokenRS256(t, priv, "jti-ws-1", "sid-A")
	if status, msg := rcvr.Handle(context.Background(), token); status != 200 {
		t.Fatalf("合法 logout_token 应 200，得到 %d (%s)", status, msg)
	}
	if len(revokedSIDs) != 1 || revokedSIDs[0] != "sid-A" {
		t.Fatalf("应撤销 sid-A 一次：%+v", revokedSIDs)
	}

	// sid-A 连接必须被服务端关闭（Read 报错）。
	readDone := make(chan error, 1)
	go func() {
		_, _, rerr := cA.Read(context.Background())
		readDone <- rerr
	}()
	select {
	case rerr := <-readDone:
		if rerr == nil {
			t.Fatal("sid-A 连接应已被 SLO 撤销关闭，但 Read 成功")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("sid-A 连接未在超时内被 SLO 撤销关闭")
	}

	// sid-B 仍可用（ping → pong），撤销不误伤他 sid。
	wsWrite(t, cB, map[string]any{"action": "ping"})
	var pong frame
	wsRead(t, cB, &pong)
	if pong.Type != "pong" {
		t.Fatalf("sid-B 应仍可用（期望 pong），got %+v", pong)
	}

	// 重复投递同一 logout_token：jti 去重短路，幂等 200，且不再触发撤销。
	if status, msg := rcvr.Handle(context.Background(), token); status != 200 {
		t.Fatalf("重复投递应 200（幂等），得到 %d (%s)", status, msg)
	}
	if len(revokedSIDs) != 1 {
		t.Fatalf("重复投递不应再次撤销，revokedSIDs=%+v", revokedSIDs)
	}
}

// TestSLO_InvalidTokenDoesNotRevokeWS 验签失败的 logout_token 不触碰任何 WS 连接（fail-closed）：
// 投一枚被篡改/乱码的 token → 400，两条连接仍在。
func TestSLO_InvalidTokenDoesNotRevokeWS(t *testing.T) {
	bus := eventbus.New()
	reg := sessions.NewRegistry()
	eng := newRevokeEngine(bus, reg)

	priv, _ := rsa.GenerateKey(rand.Reader, 2048)
	rcvr := slo.New(slo.Options{
		KeySource: rp.NewKeysFromSet(map[string]*rsa.PublicKey{sloWSKID: &priv.PublicKey}),
		Issuer:    sloWSIssuer,
		ClientID:  sloWSClient,
		Revoker: slo.RevokerFrom(func(ctx context.Context, sid string) error {
			_, rerr := reg.RevokeBySID(ctx, sid)
			return rerr
		}),
	})

	cA := dialWSWithToken(t, eng, "sid-A")
	wsWrite(t, cA, map[string]any{"action": "attach"})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && reg.ActiveCount("sid-A") != 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if reg.ActiveCount("sid-A") != 1 {
		t.Fatalf("sid-A 应登记 1 条，得到 %d", reg.ActiveCount("sid-A"))
	}

	// 乱码 token（非 JWT）→ 验签失败 400。
	if status, _ := rcvr.Handle(context.Background(), "not-a-jwt"); status != 400 {
		t.Fatalf("非法 token 应 400，得到 %d", status)
	}
	// 连接未被撤销：仍登记在册、仍可 ping。
	if reg.ActiveCount("sid-A") != 1 {
		t.Fatalf("非法 token 不应撤销连接，ActiveCount=%d", reg.ActiveCount("sid-A"))
	}
	wsWrite(t, cA, map[string]any{"action": "ping"})
	var pong frame
	wsRead(t, cA, &pong)
	if pong.Type != "pong" {
		t.Fatalf("sid-A 应仍可用（期望 pong），got %+v", pong)
	}
}
