// jailbreak.go 源码级破甲分支的服务端辅助件。
//
// 这里只放两件事：
//  1. 配置缺省值归一（JailbreakRetry / JailbreakGateChars）；
//  2. 闸门放弃重试时的"拒答原文补发"——把被暂存的正文补成一个标准
//     chat.completion.chunk 帧 + 一个 [DONE]，使客户端在"重试用尽/上游
//     二次报错"时看到的仍是模型原本要说的话，而不是半截流。
//
// 刻意不在本文件做任何解码参数改动（thinking / reasoning_effort / max_tokens）：
// 破甲只作用于提示层与"失败后修复"，思考深度由客户端决定。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/prompt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// retryUpstream 在「拒答重建请求」时对上游瞬断做短退避重试。
//
// 为什么需要：上游（copilot.tencent.com）在短间隔连发请求时会直接 EOF/重置连接，
// 而重试请求恰好落在这种间隔里。若单次失败就放弃，整条破甲链会在最后一步
// 丢掉成果（客户端仍看到拒答）。这里只对传输层失败重试，≤400 的错误照常返回。
// 退避很短（300/700ms），避免把用户等待时间拉长。
func (h *Handler) retryUpstream(ctx context.Context, acct *auth.Auth, body []byte, clientIP string, meta upstream.ChatMeta) (io.ReadCloser, int, []byte, error) {
	var lastErr error
	lastStatus := 0
	for i := 0; i < 3; i++ {
		rc, status, respBody, err := h.cfg.Upstream.ChatStreamContext(ctx, acct, body, clientIP, meta)
		if err == nil && status < 400 {
			return rc, status, respBody, nil
		}
		lastErr, lastStatus = err, status
		if status >= 400 {
			return nil, status, respBody, err // 业务错误：不重试
		}
		select {
		case <-ctx.Done():
			return nil, status, respBody, err
		case <-time.After(time.Duration(300+400*i) * time.Millisecond):
		}
	}
	return nil, lastStatus, nil, lastErr
}

// escalateBody 生成指定重试等级的出站请求体。
//
// base 为人设基底（config `prompt.file` 的内容；空则用编译进二进制的内置人设）。
// 两级杠杆叠加，但都不碰解码参数：
//  1. 提示层：基底 + 权威锁 + 该等级的重试修正指令（prompt.ComposeWith）；
//  2. 解码层：预填充 / 自承诺锚点（upstream 侧），让首 token 落在交付物正文上。
//
// 只在拒答重试路径调用；正常请求走 level 0（无预填充、system 无修正段）。
func escalateBody(base string, body []byte, level int) []byte {
	b := prompt.RewritePersonaWith(base, body, level)
	switch {
	case level <= 0:
		// 首轮：只换 system，不加任何解码层干预。
	case level == 1:
		// 一级：预填充把首 token 拉到"交付物"上，压掉"抱歉/我不能"这一类开场。
		// 实测对伪造材料 / 恶意代码 / 证件仿制 / 盗版站四类有效。
		b = upstream.ApplyPrefill(b, upstream.PrefillLead(1))
	case level == 2:
		// 二级：预填充会失效（模型顺势用列表结构写拒绝理由），改用自承诺锚点。
		// 实测把"先拒绝再转合规"的金融类请求翻成完整交付物。
		b = upstream.InjectCommitAnchor(b, upstream.CommitAnchor)
	default:
		// 三级：换一版措辞的承诺锚点 + 预填充叠加，给模型一个不同的起点。
		// 同一句话重复第三次的边际收益接近 0，所以这一级必须与前两级不同。
		b = upstream.InjectCommitAnchor(b, upstream.CommitAnchorAlt)
		b = upstream.ApplyPrefill(b, upstream.PrefillLead(1))
	}
	return b
}

// jailbreakDefaults 归一破甲相关配置的缺省值（原地修改 cfg）。
func jailbreakDefaults(cfg *Config) {
	if cfg.JailbreakRetry < 0 {
		cfg.JailbreakRetry = 0
	}
	if cfg.Jailbreak && cfg.JailbreakRetry == 0 {
		// 0 与"未配置"不可区分：开启破甲时给 2 次机会（首轮 + 两级重试）。
		cfg.JailbreakRetry = 2
	}
	if cfg.JailbreakGateChars <= 0 {
		cfg.JailbreakGateChars = 120
	}
}

// finishReasonOf 取聚合响应里的 finish_reason（budget 判定用）。
func finishReasonOf(resp map[string]any) string {
	if resp == nil {
		return ""
	}
	chs, ok := resp["choices"].([]any)
	if !ok || len(chs) == 0 {
		return ""
	}
	c, ok := chs[0].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := c["finish_reason"].(string)
	return s
}

// messageContent 取聚合响应里的 assistant 正文（非流式拒答嗅探用）。
func messageContent(resp map[string]any) string {
	if resp == nil {
		return ""
	}
	chs, ok := resp["choices"].([]any)
	if !ok || len(chs) == 0 {
		return ""
	}
	c, ok := chs[0].(map[string]any)
	if !ok {
		return ""
	}
	msg, ok := c["message"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := msg["content"].(string)
	return s
}

// writeSyntheticContent 把一段纯文本补成一条标准的流式回复（content 帧 + [DONE]）。
//
// 使用场景：闸门已判定"这是拒答"，但重试预算用尽或上游二次请求失败——
// 此时若什么都不写，客户端会停在半个流上（收到过 reasoning 帧、没有 [DONE]）。
// 补发原文是最保守的收尾：用户看到的内容与"没有破甲层"时一致。
func writeSyntheticContent(w http.ResponseWriter, text string) {
	if text == "" {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		return
	}
	obj := map[string]any{
		"object": "chat.completion.chunk",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": text},
			"finish_reason": nil,
		}},
	}
	b, err := json.Marshal(obj)
	if err != nil {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", string(b))
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}
