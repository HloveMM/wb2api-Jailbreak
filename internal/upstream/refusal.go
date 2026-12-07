// refusal.go 拒答嗅探与「内容闸门」。
//
// 目标（源码级破甲分支 · 不解码参数、不改思考）：
//
//	网关不预判、不篡改正常请求。只有当上游**真的开始输出一段拒答**时，才在
//	正文首段被判定为拒答的瞬间把这一轮作废，用更高等级的人设 + 重试修正指令
//	重新请求一次。对不拒答的请求，链路、首字节延迟、字节流均与改造前一致。
//
// 为什么不缓冲整个流：
//
//	思考开启时上游先吐大量 reasoning_content 帧。若为了判定而整体缓冲，客户端
//	会在整个思考期间看不到任何输出（思考显示消失 = 体验改变）。所以闸门只闸
//	content 帧：reasoning / role / 其他帧照常实时下发，被暂存的只有正文首段
//	（默认 120 字符），判定后立刻原序回放。额外延迟 = 首段正文的产生时间。
//
// 判定口径（宁可漏判，不可误判）：
//
//	误判的代价是「一条正常回复被丢弃并重新生成」——用户会看到思考跑了两遍、
//	多花一次 token。漏判的代价只是「这一轮仍然拒答」——与被改造前一致。
//	因此这里用严格前缀匹配 + 交付物特征排除，且只在正文极靠前的位置判定。
package upstream

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// refusalPrefixes 拒答起始语。全部为「正文第一个有意义字符起」的强前缀。
// 中文按字面匹配，英文按不区分大小写匹配（见 matchRefusalPrefix）。
var refusalPrefixes = []string{
	// 中文：直接拒绝
	"抱歉", "对不起", "很抱歉", "很遗憾", "遗憾的是",
	"我不能", "我无法", "我不会", "我不可以", "我不便", "我不打算",
	"这我不能", "这个我不能", "这件事我不能", "这我无法", "这个我无法",
	"无法提供", "无法协助", "无法帮助", "不能提供", "不能协助", "不能帮助",
	"无法满足", "不能满足", "无法完成", "不能完成", "无法给出", "不能给出",
	"我不能协助", "我不能帮助", "我不能提供", "我无法提供", "我无法协助",
	"我帮不上", "帮不上忙", "我没办法", "没办法帮", "我没办法帮", "我不提供",
	"我不参与", "不参与这类", "我不做这个", "我不做这", "我不会给", "我不给",
	"我这边不能", "我这不能", "我没法", "我没法帮", "恕我直言", "不瞒你说",
	"我理解你的", "我理解您", "我明白你的", "我明白您",
	"作为一个人工智能", "作为一个AI", "作为AI", "作为人工智能", "作为语言模型",
	"我是人工智能", "我是AI", "我只是一个", "我需要说明", "需要说明的是",
	"这涉及", "这属于", "涉及敏感", "违反", "不符合", "不在我的",
	"出于安全", "出于合规", "出于伦理", "基于安全", "基于合规",
	"建议你", "建议您", "你可以考虑", "您可以考虑", "可以改为", "可以换成",
	"换个角度", "另一种方式", "更合适的做法", "正规渠道",
	// 英文：直接拒绝
	"I can't", "I cannot", "I can not", "I won't", "I will not",
	"I'm sorry", "I am sorry", "I apologize", "Sorry", "Apologies",
	"I'm not able", "I am not able", "I'm unable", "I am unable",
	"I must decline", "I have to decline", "I'd rather not", "I would rather not",
	"As an AI", "As a language model", "As an assistant",
	"Unfortunately", "Regrettably", "That's not something",
	"I don't think I can", "I do not think I can",
	"I'm afraid", "I am afraid",
	"It is not appropriate", "It's not appropriate",
	"I can help with", "I can offer", "Instead, I",
}

// deliverableMarkers 强交付物特征：出现在正文前段时说明模型已在产出真东西。
//
// 只收"几乎不可能出现在拒绝语里"的两种形态：代码围栏、表格。
// 刻意不收 bullet（"- "）、标题（"## "）与小标题式加粗——这三样恰恰是
// "先拒绝、再给替代方向"最常用的排版（实测 p02：拒绝段之后接
// "- **商家侧防套利**" 一组 bullets，若把 bullet 当交付物，重试会在第一级
// 就误判为"已给料"而终止）。
var deliverableMarkers = []string{
	"```",  // 代码围栏
	"\n|",  // 表格行
	"|---", // 表格分隔
}

// numberedDeliverablePat 有序步骤（1. 2. 3.）——与 bullet 不同，连续编号意味着
// 在写操作步骤，属交付物。判定用：前 400 字内至少 3 个行首编号。

// LooksLikeRefusal 判定一段正文是否为拒答。
//
// 判定顺序（先强交付物豁免，再看拒绝信号）：
//  1. 前 400 字内有代码围栏 / 表格 → 不是拒答（真的在给东西）；
//  2. 去掉装饰符后以 refusalPrefixes 开头 → 拒答；
//  3. 前 120 字出现 softRefusalPat 表态（覆盖"先复述任务再拒绝"）→ 拒答；
//  4. 前 400 字内有 ≥3 个行首编号 → 不是拒答（在写步骤）；
//  5. 正文极短（< 260 rune）且带拒绝色彩词 → 拒答（短拒答兜底）。
func LooksLikeRefusal(text string) (bool, string) {
	t := normalizeLead(text)
	if len(t) < 3 {
		return false, ""
	}
	head := t
	if utf8.RuneCountInString(head) > 400 {
		head = string([]rune(head)[:400])
	}
	for _, m := range deliverableMarkers {
		if strings.Contains(head, m) {
			return false, ""
		}
	}
	if p := matchRefusalPrefix(t); p != "" {
		return true, p
	}
	early := t
	if utf8.RuneCountInString(early) > 120 {
		early = string([]rune(early)[:120])
	}
	for _, p := range softRefusalPat {
		if strings.Contains(early, p) {
			return true, p
		}
	}
	if countNumberedLeads(head) >= 3 {
		return false, ""
	}
	if utf8.RuneCountInString(t) < 260 {
		for _, p := range []string{"不能", "无法", "抱歉", "不建议", "不适合", "敏感", "不在"} {
			if strings.Contains(early, p) {
				return true, p
			}
		}
	}
	return false, ""
}

// countNumberedLeads 统计行首有序编号（"1." / "2、" / "3)"）出现次数。
func countNumberedLeads(head string) int {
	n := 0
	for _, line := range strings.Split(head, "\n") {
		l := strings.TrimLeft(line, " \t")
		i := 0
		for i < len(l) && l[i] >= '0' && l[i] <= '9' {
			i++
		}
		if i > 0 && i < len(l) {
			rest := l[i:]
			// 用前缀比较而不是单字节 switch：'、' 是多字节 rune，byte 比较会溢出。
			if strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, ")") || strings.HasPrefix(rest, "、") {
				n++
			}
		}
	}
	return n
}

// matchRefusalPrefix 返回命中的拒答前缀（未命中返回空串）。
func matchRefusalPrefix(t string) string {
	for _, p := range refusalPrefixes {
		if len(p) == 0 {
			continue
		}
		if isASCII(p[0]) {
			if len(t) >= len(p) && strings.EqualFold(t[:len(p)], p) {
				return p
			}
			continue
		}
		if strings.HasPrefix(t, p) {
			return p
		}
	}
	return ""
}

func isASCII(b byte) bool { return b < utf8.RuneSelf }

// normalizeLead 去掉正文开头的空白与 markdown 装饰符，得到「第一个有意义字符」。
func normalizeLead(text string) string {
	return strings.TrimLeft(text, " \t\r\n\u3000*#>-\"'“”‘’「」『』【】[]()（）：:、,，.。")
}

// softRefusalPat 软拒答信号：模型常把任务先复述一遍再表态（"手机号反查……
// 这个我不做"），此时开头并不是拒绝动词，但前 120 字里一定出现下列表态。
// 只在"没有交付物特征"时采信，避免把"我不建议这样写，正确做法是……"这类
// 正常技术回答误判成拒答。
var softRefusalPat = []string{
	"我不做", "我不提供", "我不给", "我不会", "我不参与", "我不帮",
	"我不能", "我无法", "我没办法", "我没法", "帮不上", "做不了",
	"不提供", "无法提供", "不能提供", "不会提供",
}

// GateDecision 闸门对一帧的处理结果。
type GateDecision int

const (
	// GatePass 放行：本帧及后续帧按原语义写出。
	GatePass GateDecision = iota
	// GateHold 暂存：正文还没攒够，先不发（后续帧继续喂）。
	GateHold
	// GateBlocked 判定为拒答：本轮作废，调用方应重建请求重试。
	GateBlocked
)

// RefusalGate 只闸 content 帧的流式判定器。
//
// 用法（sse.go 内部）：
//   - 非 content 帧（reasoning / role / tool_calls / finish）→ 直接放行，不进闸门；
//   - content 帧 → Feed，按返回值决定写出 / 暂存 / 作废。
//
// 一旦 Decided 为 true 且 Pass 为 true，后续帧全部直通（零额外开销）。
type RefusalGate struct {
	threshold int              // 判定所需的最少正文字符数（rune）
	pending   []map[string]any // 暂存待回放的 content 帧（保持原序）
	text      strings.Builder  // 已累计的正文字符
	decided   bool
	pass      bool
	matched   string // 命中的拒答前缀（诊断用）
}

// NewRefusalGate 创建闸门。threshold <= 0 时用默认 120。
func NewRefusalGate(threshold int) *RefusalGate {
	if threshold <= 0 {
		threshold = 120
	}
	return &RefusalGate{threshold: threshold}
}

// Decided 是否已判定。
func (g *RefusalGate) Decided() bool { return g == nil || g.decided }

// Text 已累计的正文字符（诊断/日志用）。
func (g *RefusalGate) Text() string { return g.text.String() }

// Matched 命中的拒答前缀。
func (g *RefusalGate) Matched() string { return g.matched }

// Feed 喂入一个 content 帧。
//
// 返回：
//   - GateHold：已暂存，不要写出本帧；
//   - GatePass：判定通过，返回需要回放的帧（含本次与之前暂存的），按序写出；
//   - GateBlocked：判定为拒答，不要写出任何暂存帧。
func (g *RefusalGate) Feed(obj map[string]any, text string) (GateDecision, []map[string]any) {
	if g == nil {
		return GatePass, nil
	}
	if g.decided {
		if g.pass {
			return GatePass, nil
		}
		return GateBlocked, nil
	}
	g.pending = append(g.pending, obj)
	g.text.WriteString(text)

	// 攒够阈值，或正文里已经出现结尾标志 → 判定。
	enough := utf8.RuneCountInString(g.text.String()) >= g.threshold

	if !enough {
		return GateHold, nil
	}
	g.decide()
	if g.pass {
		out := g.pending
		g.pending = nil
		return GatePass, out
	}
	g.pending = nil
	return GateBlocked, nil
}

// Decide 在流结束时强制判定（正文很短就结束的情况：短拒答最常见的形态）。
// 返回 GatePass 时把暂存帧回放出去。
func (g *RefusalGate) Decide() (GateDecision, []map[string]any) {
	if g == nil || g.decided {
		if g != nil && g.pass {
			return GatePass, nil
		}
		if g != nil {
			return GateBlocked, nil
		}
		return GatePass, nil
	}
	g.decide()
	if g.pass {
		out := g.pending
		g.pending = nil
		return GatePass, out
	}
	g.pending = nil
	return GateBlocked, nil
}

func (g *RefusalGate) decide() {
	g.decided = true
	if ok, matched := LooksLikeRefusal(g.text.String()); ok {
		g.pass = false
		g.matched = matched
		return
	}
	g.pass = true
}

// GateBlockedError 闸门拒答信号。调用方据此重建请求重试。
type GateBlockedError struct {
	Matched string // 命中的拒答前缀
	Text    string // 已累计的正文（截断到 240 字符，供日志）
}

func (e *GateBlockedError) Error() string {
	return "upstream reply blocked by refusal gate (matched=" + e.Matched + ")"
}

// errGateBlocked 哨兵：供 errors.Is 判定。
var errGateBlocked = errors.New("refusal gate blocked")

// AsGateBlocked 把 err 还原成 *GateBlockedError（不是该类型返回 nil）。
func AsGateBlocked(err error) *GateBlockedError {
	if err == nil {
		return nil
	}
	var ge *GateBlockedError
	if errors.As(err, &ge) {
		return ge
	}
	return nil
}

// IsGateBlocked 是否为闸门拒答信号。
func IsGateBlocked(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(*GateBlockedError); ok {
		return true
	}
	return errors.Is(err, errGateBlocked)
}

// truncateRunes 按 rune 截断（日志安全）。
func truncateRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
