package api

// /code/v1 多轮会话复用（prompt cache 落地）。
//
// 背景：引擎（qodercli）每次新起进程/新 session 都会带一份动态前缀，跨进程
// prompt cache 只有极少的固定前缀能命中（实测 Qwen3.8-Flash 在全新会话里
// 连续两次发送同一份 10k token 提示，cache_read 都是 0）；同一引擎 session
// 内继续追发 user 消息时上下文前缀一致，实测 Qwen3.8-Flash 第 2 轮
// cached_tokens = 11061/11118（≈99.5%），第 3 轮 11112/11178。
//
// 做法：把普通的（无客户端工具、无思考参数）多轮请求映射到一个长驻
// code.Session 上。客户端仍按 OpenAI 无状态协议回放完整 messages，网关按
// 「消息列表前缀哈希」找回会话，只把新增的尾部 user 消息发给引擎（历史已经
// 在引擎上下文里），因此每轮请求都复用同一份前缀、稳定命中缓存。
//
// 约束：
//   - 会话按调用方身份（owner）+ 模型别名 + 工作目录 + 引擎参数隔离；
//   - 只有请求是上次消息列表的严格延续（追加 [user] 或 [assistant, user]）才复用；
//   - 截断（max_tokens/stop 命中）、出错、客户端断开的轮次不保留会话；
//   - 空闲超过 TTL 或超过容量上限的会话由后台回收并 Close（杀进程）；
//   - 带思考参数（thinking / reasoning_effort / budget）的请求同样进入会话池，
//     参数并入会话签名；若上游拒绝该思考参数（仅在首轮可能出现），丢弃拒绝
//     终态、关闭旧会话、去掉思考参数重建一次并静默重试（见 sessionThinkingFallback）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/rsfree/sophteam2api/internal/code"
)

const (
	defaultChatSessionTTL = 10 * time.Minute
	defaultChatSessionMax = 32
)

// chatSession 是一条跨 HTTP 请求存活的多轮引擎会话。
type chatSession struct {
	// mu 覆盖一次 HTTP 请求的整轮：写 prompt → 读事件 → 写响应。
	// 查找命中时用 TryLock 抢占，拿不到就当没有可复用会话（不阻塞请求）。
	mu sync.Mutex

	sess    *code.Session
	owner   [sha256.Size]byte
	alias   string
	workdir string
	sig     string

	// stateKey / stateLen 描述已经吸收进引擎上下文的完整 messages 列表
	// （包含客户端回放的 assistant 消息），用于下一轮做前缀匹配。
	stateKey string
	stateLen int
	// priorCredits 是上一次 result.total_credits。引擎对同一会话的 total_credits
	// 按会话累计（实测 0.1986 → 0.2170 → 0.2348），下发前需减去基线得到本轮增量。
	priorCredits float64
	// lastReply 是上一轮下发给客户端的 assistant 正文；下一轮若回放了
	// assistant 消息，必须与它一致才允许续聊（防止编辑历史后误用旧上下文）。
	lastReply string
	turns     int
	at        time.Time
}

type chatSessionPool struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	byKey map[string]*chatSession // stateKey → 空闲会话
	all   map[*chatSession]struct{}
}

func newChatSessionPool(ttl time.Duration, max int) *chatSessionPool {
	if ttl <= 0 {
		ttl = defaultChatSessionTTL
	}
	if max <= 0 {
		max = defaultChatSessionMax
	}
	return &chatSessionPool{
		ttl:   ttl,
		max:   max,
		byKey: map[string]*chatSession{},
		all:   map[*chatSession]struct{}{},
	}
}

func (p *chatSessionPool) gcLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		p.gc()
	}
}

// gc 回收空闲超时的会话：TryLock 失败的（有请求在用）留给下一轮。
func (p *chatSessionPool) gc() int {
	var victims []*chatSession
	p.mu.Lock()
	for cs := range p.all {
		if time.Since(cs.at) < p.ttl {
			continue
		}
		if cs.mu.TryLock() {
			delete(p.all, cs)
			if p.byKey[cs.stateKey] == cs {
				delete(p.byKey, cs.stateKey)
			}
			victims = append(victims, cs)
		}
	}
	p.mu.Unlock()
	for _, cs := range victims {
		cs.sess.Close()
		cs.mu.Unlock()
	}
	return len(victims)
}

// makeRoom 在新建会话前按最久空闲优先淘汰，保证长驻进程数量有上限。
// 所有会话都在忙时允许临时超额，不阻塞新请求。
func (p *chatSessionPool) makeRoom() {
	var victims []*chatSession
	p.mu.Lock()
	if len(p.all) >= p.max {
		list := make([]*chatSession, 0, len(p.all))
		for cs := range p.all {
			list = append(list, cs)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
		for _, cs := range list {
			if len(p.all) < p.max {
				break
			}
			if cs.mu.TryLock() {
				delete(p.all, cs)
				if p.byKey[cs.stateKey] == cs {
					delete(p.byKey, cs.stateKey)
				}
				victims = append(victims, cs)
			}
		}
	}
	p.mu.Unlock()
	for _, cs := range victims {
		cs.sess.Close()
		cs.mu.Unlock()
	}
}

// take 从索引摘除并锁定一个前缀匹配的空闲会话；不可用（过期/已死/被占用）返回 nil。
func (p *chatSessionPool) take(key string, stateLen int) *chatSession {
	p.mu.Lock()
	cs := p.byKey[key]
	if cs != nil {
		delete(p.byKey, key)
	}
	p.mu.Unlock()
	if cs == nil {
		return nil
	}
	if !cs.mu.TryLock() {
		return nil
	}
	if cs.stateKey != key || cs.stateLen != stateLen || time.Since(cs.at) >= p.ttl || !cs.sess.Alive() {
		p.remove(cs)
		cs.sess.Close()
		cs.mu.Unlock()
		return nil
	}
	return cs
}

// takeReusable 按消息列表的历史前缀找回可续聊的会话。
// 前缀 msgs[:k] 必须等于会话已吸收的 messages；余下消息只接受两种标准续轮形状：
//
//	[user]             客户端未回放上一条 assistant
//	[assistant, user]  标准 OpenAI 多轮回放
//
// 返回已加锁会话和前缀长度 k；未命中返回 nil, 0。
func (p *chatSessionPool) takeReusable(msgs []chatMessage, hashes []string) (*chatSession, int) {
	n := len(msgs)
	if n < 2 || len(hashes) != n+1 {
		return nil, 0
	}
	for _, k := range []int{n - 2, n - 1} {
		if k <= 0 || k >= n {
			continue
		}
		tail := msgs[k:]
		switch len(tail) {
		case 1:
			if tail[0].Role != "user" {
				continue
			}
		case 2:
			if tail[0].Role != "assistant" || tail[1].Role != "user" {
				continue
			}
		default:
			continue
		}
		if cs := p.take(hashes[k], k); cs != nil {
			return cs, k
		}
	}
	return nil, 0
}

// publish 把完成一轮的会话放回索引（按新的 stateKey）。
func (p *chatSessionPool) publish(cs *chatSession) {
	cs.at = time.Now()
	var old *chatSession
	p.mu.Lock()
	p.all[cs] = struct{}{}
	if cur := p.byKey[cs.stateKey]; cur != nil && cur != cs {
		old = cur
		delete(p.all, cur)
	}
	p.byKey[cs.stateKey] = cs
	p.mu.Unlock()
	if old != nil && old.mu.TryLock() {
		old.sess.Close()
		old.mu.Unlock()
	}
}

// remove 把会话从所有索引中摘除（调用方需持有 cs.mu）。
func (p *chatSessionPool) remove(cs *chatSession) {
	p.mu.Lock()
	delete(p.all, cs)
	if p.byKey[cs.stateKey] == cs {
		delete(p.byKey, cs.stateKey)
	}
	p.mu.Unlock()
}

// creditDelta 把会话累计的 total_credits 换算成本轮增量。
func (cs *chatSession) creditDelta(total float64) float64 {
	if total <= 0 {
		return 0
	}
	d := total - cs.priorCredits
	if d < 0 {
		return total
	}
	return d
}

// turnChannels 把长会话的下一轮事件包装成与一次性 Stream 相同的 (events, errs)：
// 读到 result 行即把 nil 写入 errs 并关闭 events（会话本身继续存活）。
func (cs *chatSession) turnChannels(ctx context.Context) (<-chan []byte, <-chan error) {
	events := make(chan []byte, 64)
	errs := make(chan error, 1)
	go func() {
		defer close(events)
		for {
			select {
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			case line, ok := <-cs.sess.Events:
				if !ok {
					err := <-cs.sess.Errs
					if err == nil {
						err = errInterrupted
					}
					errs <- err
					return
				}
				if isEngineResultLine(line) {
					select {
					case events <- line:
						errs <- nil
					case <-ctx.Done():
						errs <- ctx.Err()
					}
					return
				}
				// 注意：不能在这里 select cs.sess.Done()。引擎输出完 result 就退出时，
				// Done 会与「Events 里仍有未消费的缓冲行」同时就绪，select 随机选中
				// Done 会丢掉已到达的 result 并误报 stream_interrupted；进程退出后
				// Events 会被关闭，下一轮循环自然走到 !ok 分支。
				select {
				case events <- line:
				case <-ctx.Done():
					errs <- ctx.Err()
					return
				}
			}
		}
	}()
	return events, errs
}

func isEngineResultLine(line []byte) bool {
	var probe struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(line, &probe) == nil && probe.Type == "result"
}

// chatSessionSig 是影响引擎会话上下文的请求级参数签名。
// 配置级参数（system prompt / --tools ""）在同进程生命周期内固定，无需入签名。
func chatSessionSig(req code.Request) string {
	return fmt.Sprintf("p=%s;t=%s;b=%d;e=%s;c=%t;sp=%s",
		req.PermissionMode, req.Thinking, req.ThinkingBudget, req.ReasoningEffort,
		req.ClearSystemPrompt, req.SystemPrompt)
}

// chatMessageDigest 把一条 OpenAI 消息归一化成确定性字节串。
// content 可能是字符串或内容块数组，JSON 键序/空白因客户端而异，统一 unmarshal
// 后再 marshal（Go 对 map 键排序），确保同一历史在不同请求里哈希一致。
func chatMessageDigest(m chatMessage) string {
	content := "null"
	if len(m.Content) > 0 {
		var v any
		if err := json.Unmarshal(m.Content, &v); err == nil {
			if b, err := json.Marshal(v); err == nil {
				content = string(b)
			}
		} else {
			content = string(m.Content)
		}
	}
	type canonCall struct {
		ID, Type, Name, Args string
	}
	var calls []canonCall
	for _, tc := range m.ToolCalls {
		calls = append(calls, canonCall{tc.ID, tc.Type, tc.Function.Name, tc.Function.Arguments})
	}
	b, _ := json.Marshal(struct {
		Role       string      `json:"role"`
		Content    string      `json:"content"`
		ToolCallID string      `json:"tool_call_id,omitempty"`
		Name       string      `json:"name,omitempty"`
		ToolCalls  []canonCall `json:"tool_calls,omitempty"`
	}{m.Role, content, m.ToolCallID, m.Name, calls})
	return string(b)
}

// chatSessionHashes 计算 messages 每个前缀（0..len）的链式哈希。
// 哈希种子包含 owner / 模型别名 / 工作目录 / 引擎参数，任一维度不同都不会命中。
func chatSessionHashes(owner [sha256.Size]byte, alias, workdir string, req code.Request, msgs []chatMessage) []string {
	h := sha256.New()
	fmt.Fprintf(h, "sophteam-chat-session-v1\x00%s\x00%s\x00%s\x00%s",
		hex.EncodeToString(owner[:]), alias, workdir, chatSessionSig(req))
	out := make([]string, len(msgs)+1)
	out[0] = hex.EncodeToString(h.Sum(nil))
	for i, m := range msgs {
		h.Write([]byte{0})
		h.Write([]byte(chatMessageDigest(m)))
		out[i+1] = hex.EncodeToString(h.Sum(nil))
	}
	return out
}

// chatSessions 返回该 Server 的会话池（首次使用时按配置惰性创建）。
func (s *Server) chatSessions() *chatSessionPool {
	s.chatSessMu.Lock()
	defer s.chatSessMu.Unlock()
	if s.chatSessPool == nil {
		ttl := s.ChatSessionTTL
		if ttl <= 0 {
			ttl = defaultChatSessionTTL
		}
		max := s.ChatSessionMax
		if max <= 0 {
			max = defaultChatSessionMax
		}
		s.chatSessPool = newChatSessionPool(ttl, max)
		go s.chatSessPool.gcLoop()
	}
	return s.chatSessPool
}

// ChatSessionStats 暴露会话池状态，供 /healthz 观察（会话数 / 索引数 / 上限 / TTL）。
func (s *Server) ChatSessionStats() map[string]any {
	p := s.chatSessions()
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"sessions":    len(p.all),
		"indexed":     len(p.byKey),
		"max":         p.max,
		"ttl_seconds": int(p.ttl.Seconds()),
	}
}

// openChatSession 为普通（无客户端工具、无思考参数）请求取得一条会话轮次通道。
// 命中历史前缀时复用长驻 Session，仅发送新增的尾部消息；否则新建 Session。
// 返回的 chatSession 处于加锁状态，调用方必须通过 finishChatSession 收尾。
func (s *Server) openChatSession(ctx context.Context, pool *chatSessionPool, owner [sha256.Size]byte, alias, workdir string, runReq code.Request, msgs []chatMessage, hashes []string) (*chatSession, <-chan []byte, <-chan error, error) {
	if cs, k := pool.takeReusable(msgs, hashes); cs != nil {
		// 引擎上下文里已有上一轮 assistant 输出，续聊只追加其后的新消息。
		tail := msgs[k:]
		replyOK := len(tail) != 2 || contentText(tail[0].Content) == cs.lastReply
		if replyOK {
			if len(tail) > 0 && tail[0].Role == "assistant" {
				tail = tail[1:]
			}
			turnPrompt, err := flattenMessages(tail)
			if err == nil {
				images := resolveImageURLs(extractImages(tail))
				if err = cs.sess.SendUser(turnPrompt, images); err == nil {
					ev, er := cs.turnChannels(ctx)
					return cs, ev, er, nil
				}
			}
		}
		// 历史回放的 assistant 与上一轮输出不符，或复用发送失败：
		// 丢弃旧会话，按完整历史新建，保证引擎上下文与客户端一致。
		pool.remove(cs)
		cs.sess.Close()
		cs.mu.Unlock()
	}

	pool.makeRoom()
	sess, err := s.Code.RunSession(context.Background(), runReq)
	if err != nil {
		return nil, nil, nil, err
	}
	cs := &chatSession{
		sess:     sess,
		owner:    owner,
		alias:    alias,
		workdir:  workdir,
		sig:      chatSessionSig(runReq),
		stateKey: hashes[len(hashes)-1],
		stateLen: len(msgs),
		at:       time.Now(),
	}
	cs.mu.Lock()
	ev, er := cs.turnChannels(ctx)
	return cs, ev, er, nil
}

// finishChatSession 收尾一次会话轮次：只有成功且未截断才把会话放回索引；
// 否则移除并关闭引擎进程。调用时 cs.mu 必须由当前请求持有。
func (s *Server) finishChatSession(cs *chatSession, keep bool, rawCredits float64, reply string, pool *chatSessionPool, hashes []string, stateLen int) {
	if cs == nil {
		return
	}
	if keep && cs.sess.Alive() && stateLen+1 == len(hashes) {
		cs.priorCredits = rawCredits
		cs.lastReply = reply
		cs.turns++
		cs.stateKey = hashes[stateLen]
		cs.stateLen = stateLen
		pool.publish(cs)
	} else {
		pool.remove(cs)
		cs.sess.Close()
	}
	cs.mu.Unlock()
}

// chatSessionTurn 持有一次 HTTP 请求绑定的会话，允许「上游拒绝思考参数」时在
// 重试后原子换成去掉思考参数的新会话，供 chatCompletions 的 defer 收尾读取。
type chatSessionTurn struct {
	mu     sync.Mutex
	cs     *chatSession
	hashes []string
	req    code.Request
}

func (t *chatSessionTurn) set(cs *chatSession, hashes []string, req code.Request) {
	t.mu.Lock()
	t.cs, t.hashes, t.req = cs, hashes, req
	t.mu.Unlock()
}

func (t *chatSessionTurn) get() (*chatSession, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cs, t.hashes
}

func (t *chatSessionTurn) request() code.Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.req
}

// sessionThinkingFallback 包装会话事件流：若带思考参数的会话被上游整单拒绝
// （result is_error + 「The model service rejected this request.」，引擎拒绝前只会
// 发一条 synthetic 错误通知，parseEngine 已抑制），则丢弃该终态、关闭旧会话、
// 记住该模型不支持该思考参数、去掉思考参数重建会话并透明重试一次。
//
// 重试成功后 turn 指向新会话与新哈希，后续续聊照常入池。
func (s *Server) sessionThinkingFallback(ctx context.Context, r *http.Request, pool *chatSessionPool, owner [sha256.Size]byte, alias, workdir, displayModel string, msgs []chatMessage, turn *chatSessionTurn, firstEvents <-chan []byte, firstErrs <-chan error) (<-chan []byte, <-chan error) {
	out := make(chan []byte, 64)
	outErr := make(chan error, 1)
	go func() {
		defer close(out)
		events, errs := firstEvents, firstErrs
		retried := false
		for {
			rejected := false
			for line := range events {
				if !retried && isRejectedStreamLine(line) {
					rejected = true
					if ev, ok := rejectedEngineEvent(line); ok {
						s.noteCodeAttempt(r, displayModel, engineEventToErrEvent(ev, displayModel))
					}
					break
				}
				select {
				case out <- line:
				case <-ctx.Done():
					// 客户端断开：排空旧流，避免引擎输出协程阻塞。
					for range events {
					}
					<-errs
					outErr <- ctx.Err()
					return
				}
			}
			if rejected {
				for range events {
				}
			}
			err := <-errs
			if rejected && !retried {
				retried = true
				s.markThinkingRejected(alias)
				log.Printf("[chat] model=%s thinking params rejected by upstream; retrying without thinking", alias)
				if old, _ := turn.get(); old != nil {
					pool.remove(old)
					old.sess.Close()
					old.mu.Unlock()
				}
				cur := turn.request()
				cur.Thinking, cur.ThinkingBudget, cur.ReasoningEffort = "", 0, ""
				hashes := chatSessionHashes(owner, alias, workdir, cur, msgs)
				cs2, ev2, er2, serr := s.openChatSession(ctx, pool, owner, alias, workdir, cur, msgs, hashes)
				if serr != nil {
					turn.set(nil, nil, cur)
					outErr <- serr
					return
				}
				turn.set(cs2, hashes, cur)
				events, errs = ev2, er2
				continue
			}
			outErr <- err
			return
		}
	}()
	return out, outErr
}
