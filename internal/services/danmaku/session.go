package danmaku

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/processors"
	"github.com/bilirec/bilirec/pkg/backoff"
	"github.com/bilirec/bilirec/pkg/ds"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/utils"
)

const (
	danmakuEventType   = "danmaku"
	superChatEventType = "super_chat"
	giftEventType      = "gift"
	guardEventType     = "guard"
	rawEventType       = "raw"

	// The built-in danmaku entry used when the API host list is empty or all
	// candidates fail. It mirrors bilibili.GetDanmuInfo's fallback (same host
	// and wss port) so anonymous recording keeps working.
	defaultDanmakuHost    = "broadcastlv.chat.bilibili.com"
	defaultDanmakuWssPort = 443

	// superChatDedupCapacity bounds the per-session SC id table. Bilibili may
	// deliver the same SC on both SUPER_CHAT_MESSAGE and
	// SUPER_CHAT_MESSAGE_JP; keeping only the most recent ids avoids unbounded
	// memory growth in long recordings.
	superChatDedupCapacity = 1024
)

// rotateRequest asks the writer goroutine to finalize the current danmaku file
// and start a new one paired with the next video segment.
type rotateRequest struct {
	videoPath    string
	segmentStart time.Time
}

// session is the per-room danmaku recording worker: one connection supervisor
// goroutine and one writer goroutine. It never blocks the recorder. When the
// message channel is full, DANMAKU_OVERFLOW_POLICY decides whether to drop
// (default) or block the websocket handler until space is available.
type session struct {
	roomID  int
	meta    RoomMeta
	svc     *Service
	encoder FormatEncoder

	// options are fixed for the session (docs/FEATURES-V2.md §4).
	types     DanmakuTypes
	transport string

	ctx    context.Context
	cancel context.CancelFunc

	msgCh          chan []byte
	rotateCh       chan rotateRequest
	discardCh      chan struct{}
	supervisorDone chan struct{}
	done           chan struct{}

	exiting         atomic.Bool
	pendingDiscards ds.Set[string]

	segmentStartNano atomic.Int64
	dropped          atomic.Uint64
	bytesWritten     atomic.Uint64

	// writer state owned by writeLoop; nil between segments.
	writer    *pipeline.Pipe[[]byte]
	curPath   string
	writerCtx context.Context

	// superChatSeen deduplicates Super Chat events delivered under both the
	// ordinary and JP command names (biliup 98370ec). Zero value is usable.
	superChatSeen superChatDedup
}

func newSession(roomID int, meta RoomMeta, svc *Service, enc FormatEncoder, recCtx context.Context, options SessionOptions) *session {
	ctx, cancel := context.WithCancel(recCtx)
	s := &session{
		roomID:          roomID,
		meta:            meta,
		svc:             svc,
		encoder:         enc,
		types:           options.Types,
		transport:       normalizeTransport(options.Transport),
		ctx:             ctx,
		cancel:          cancel,
		msgCh:           make(chan []byte, config.ReadOnly.DanmakuChanBufferSize()),
		rotateCh:        make(chan rotateRequest, 1),
		discardCh:       make(chan struct{}, 1),
		supervisorDone:  make(chan struct{}),
		done:            make(chan struct{}),
		pendingDiscards: ds.NewSyncedSet[string](),
	}
	return s
}

// isDone reports whether the connection supervisor has exited, i.e. the
// session is tearing down and a new one may replace it.
func (s *session) isDone() bool {
	select {
	case <-s.supervisorDone:
		return true
	default:
		return false
	}
}

func (s *session) segmentStart() time.Time {
	return time.Unix(0, s.segmentStartNano.Load())
}

// supervise runs the reconnect loop until the recording context is canceled.
// Danmaku loss is acceptable; the loop never gives up on its own.
func (s *session) supervise() {
	defer log.RecoverPanic(fmt.Sprintf("房间 %d 弹幕连接监督", s.roomID))
	defer close(s.supervisorDone)
	defer close(s.msgCh)

	bo := backoff.NewSequence(2*time.Second, 2*time.Second, 2*time.Second, 5*time.Second, 10*time.Second, 15*time.Second)
	attempt := 0
	for {
		if s.ctx.Err() != nil {
			return
		}
		s.svc.metrics.DanmakuConnectionAttempt(s.roomID)
		if attempt > 0 {
			s.svc.metrics.DanmakuReconnect(s.roomID)
		}
		attempt++
		connectedAt := time.Now()
		err := s.runOnce()
		s.svc.metrics.DanmakuConnectionActive(s.roomID, false)
		if s.ctx.Err() != nil {
			return
		}
		if time.Since(connectedAt) > time.Minute {
			bo.Reset()
		}
		delay := bo.Next()
		log.Warnf("房间 %d 弹幕连接断开（%v），%v 后重连", s.roomID, err, delay)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-s.ctx.Done():
			timer.Stop()
			return
		}
	}
}

func (s *session) runOnce() error {
	protocolRoomID := int(s.meta.RoomID)
	info, err := s.svc.bilic.GetDanmuInfo(s.ctx, protocolRoomID)
	if err != nil {
		return err
	}
	uid, buvid := s.svc.bilic.DanmakuIdentity()

	// Try every candidate in API order; the reconnect loop refetches a fresh
	// host list on every cycle (biliup e3bb8a1).
	hosts := danmakuHostCandidates(info.HostList)
	s.svc.metrics.DanmakuConnectionActive(s.roomID, true)
	return s.connectHosts(hosts, func(host bilibili.DanmuInfoHost, transport string) error {
		return s.connect(protocolRoomID, uid, buvid, host, info.Token, transport)
	})
}

// danmakuHostCandidates validates the API host list and returns the servers to
// try in order. Empty/blank hosts are skipped. A missing or out-of-range
// wss_port falls back to the standard wss port because livews dials
// wss://<host>:<wss_port> outside explicit ws mode, and GetDanmuInfo's own
// fallback also uses port 443.
// The built-in broadcast host is appended as a last resort when absent, like
// biliup's getDanmuInfo fallback; anonymous sessions therefore keep using it.
func danmakuHostCandidates(hosts []bilibili.DanmuInfoHost) []bilibili.DanmuInfoHost {
	candidates := make([]bilibili.DanmuInfoHost, 0, len(hosts)+1)
	hasDefault := false
	for _, h := range hosts {
		host := strings.TrimSpace(h.Host)
		if host == "" {
			continue
		}
		port := h.WssPort
		if port <= 0 || port > 65535 {
			port = defaultDanmakuWssPort
		}
		candidate := bilibili.DanmuInfoHost{Host: host, WssPort: port}
		if candidate.Host == defaultDanmakuHost && candidate.WssPort == defaultDanmakuWssPort {
			hasDefault = true
		}
		candidates = append(candidates, candidate)
	}
	if !hasDefault {
		candidates = append(candidates, bilibili.DanmuInfoHost{
			Host:    defaultDanmakuHost,
			WssPort: defaultDanmakuWssPort,
		})
	}
	return candidates
}

// danmakuDialFunc connects to one candidate with the requested transport.
// runOnce wires it to the real websocket client; tests inject fakes.
type danmakuDialFunc func(host bilibili.DanmuInfoHost, transport string) error

// connectHosts tries each candidate in order. Under the "auto" transport each
// host keeps its existing one-shot wss -> plaintext ws fallback on TLS/dial
// errors (docs/FEATURES-V2.md §4); if every candidate fails the last error is
// returned so the supervisor reconnects with a refreshed host list.
func (s *session) connectHosts(hosts []bilibili.DanmuInfoHost, dial danmakuDialFunc) error {
	var lastErr error
	for i, host := range hosts {
		err := dial(host, s.transport)
		if err != nil && s.transport == "auto" && isDialOrTLSError(err) {
			log.Warnf("房间 %d 弹幕 wss 连接失败（%s:%d，%v），尝试一次明文 ws 回退", s.roomID, host.Host, host.WssPort, err)
			err = dial(host, "ws")
		}
		if err == nil {
			if i > 0 {
				log.Infof("房间 %d 弹幕已切换到候选服务器 %s:%d", s.roomID, host.Host, host.WssPort)
			}
			return nil
		}
		lastErr = err
		if i+1 < len(hosts) {
			log.Warnf("房间 %d 弹幕候选服务器 %s:%d 连接失败（%d/%d）：%v", s.roomID, host.Host, host.WssPort, i+1, len(hosts), err)
		}
	}
	if lastErr == nil {
		return fmt.Errorf("没有可用的弹幕服务器候选")
	}
	return lastErr
}

// connect dials the danmaku websocket with the given transport and runs it.
func (s *session) connect(protocolRoomID, uid int, buvid string, host bilibili.DanmuInfoHost, token, transport string) error {
	client := bilibili.NewLiveMessageClient(protocolRoomID, uid, buvid)
	client.HandleFunc("DANMU_MSG", s.handleDanmaku)
	// JP Super Chats use the same data shape/id as ordinary ones; recording
	// both through one handler lets superChatSeen drop cross-command copies.
	for _, cmd := range superChatCommands {
		client.HandleFunc(cmd, s.handleSuperChat)
	}
	client.HandleFunc("SEND_GIFT", s.handleGift)
	client.HandleFunc("SEND_GIFT_V2", s.handleGiftV2)
	client.HandleFunc("GUARD_BUY", s.handleGuard)
	if s.types.RawEvents && s.encoder.SupportsRaw() {
		client.HandleRaw(s.handleRaw)
	}
	client.SetTransport(transport)
	return client.Run(s.ctx, host, token)
}

// superChatCommands lists the websocket commands carrying the same Super Chat
// data (biliup 98370ec registers both).
var superChatCommands = [...]string{"SUPER_CHAT_MESSAGE", "SUPER_CHAT_MESSAGE_JP"}

// isDialOrTLSError classifies connection-level failures for the auto
// wss->ws fallback. The websocket client wraps dial errors with %v, so
// classification is string based.
func isDialOrTLSError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"tls", "certificate", "x509", "dial tcp", "dial udp", "connection refused",
		"i/o timeout", "no such host", "network is unreachable", "handshake",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (s *session) handleDanmaku(raw []byte) {
	e, ok := parseDanmaku(raw)
	if !ok {
		s.svc.metrics.DanmakuParseError(s.roomID, danmakuEventType)
		return
	}
	s.svc.metrics.DanmakuMessageReceived(s.roomID, danmakuEventType)
	s.enqueue(func(buf []byte, ts string) []byte {
		return s.encoder.AppendDanmaku(buf, e, ts)
	}, danmakuEventType)
}

func (s *session) handleSuperChat(raw []byte) {
	if !s.types.SuperChat {
		return
	}
	e, err := parseSuperChat(raw)
	if err != nil {
		s.svc.metrics.DanmakuParseError(s.roomID, superChatEventType)
		log.Warnf("房间 %d SUPER_CHAT_MESSAGE(_JP) 解析失败：%v", s.roomID, err)
		return
	}
	// The same Super Chat can arrive as SUPER_CHAT_MESSAGE and
	// SUPER_CHAT_MESSAGE_JP (biliup 98370ec); record each data.id once.
	if !s.superChatSeen.markIfNew(e.ID) {
		return
	}
	s.svc.metrics.DanmakuMessageReceived(s.roomID, superChatEventType)
	s.enqueue(func(buf []byte, ts string) []byte {
		return s.encoder.AppendSuperChat(buf, e, ts)
	}, superChatEventType)
}

// superChatDedup remembers the most recent Super Chat ids with a bounded FIFO
// ring. Zero value is ready to use. A missing id (0) cannot be safely
// deduplicated and is always recorded, matching the reference implementation.
type superChatDedup struct {
	mu   sync.Mutex
	seen map[int64]struct{}
	ring [superChatDedupCapacity]int64
	next int
	n    int
}

// markIfNew reports whether id should be recorded; false means it was already
// seen within the retained window.
func (d *superChatDedup) markIfNew(id int64) bool {
	if id == 0 {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = make(map[int64]struct{})
	}
	if _, ok := d.seen[id]; ok {
		return false
	}
	if d.n == len(d.ring) {
		delete(d.seen, d.ring[d.next])
	} else {
		d.n++
	}
	d.ring[d.next] = id
	d.next = (d.next + 1) % len(d.ring)
	d.seen[id] = struct{}{}
	return true
}

func (s *session) handleGift(raw []byte) {
	if !s.types.Gift {
		return
	}
	e, err := parseGift(raw)
	if err != nil {
		s.svc.metrics.DanmakuParseError(s.roomID, giftEventType)
		log.Warnf("房间 %d SEND_GIFT 解析失败：%v", s.roomID, err)
		return
	}
	s.svc.metrics.DanmakuMessageReceived(s.roomID, giftEventType)
	s.enqueue(func(buf []byte, ts string) []byte {
		return s.encoder.AppendGift(buf, e, ts)
	}, giftEventType)
}

func (s *session) handleGiftV2(raw []byte) {
	if !s.types.Gift {
		return
	}
	gifts, err := parseGiftV2(raw)
	if err != nil {
		s.svc.metrics.DanmakuParseError(s.roomID, giftEventType)
		log.Warnf("房间 %d SEND_GIFT_V2 解析失败：%v", s.roomID, err)
		return
	}
	for _, gift := range gifts {
		s.svc.metrics.DanmakuMessageReceived(s.roomID, giftEventType)
		s.enqueue(func(buf []byte, ts string) []byte {
			return s.encoder.AppendGift(buf, gift, ts)
		}, giftEventType)
	}
}

func (s *session) handleGuard(raw []byte) {
	if !s.types.Guard {
		return
	}
	e, err := parseGuard(raw)
	if err != nil {
		s.svc.metrics.DanmakuParseError(s.roomID, guardEventType)
		log.Warnf("房间 %d GUARD_BUY 解析失败：%v", s.roomID, err)
		return
	}
	s.svc.metrics.DanmakuMessageReceived(s.roomID, guardEventType)
	s.enqueue(func(buf []byte, ts string) []byte {
		return s.encoder.AppendGuard(buf, e, ts)
	}, guardEventType)
}

// handleRaw persists an unhandled command payload when raw_events is enabled
// (JSONL only; the XML replay format ignores raw records).
func (s *session) handleRaw(cmd string, raw []byte) {
	if !s.types.RawEvents || !s.encoder.SupportsRaw() {
		return
	}
	s.enqueue(func(buf []byte, ts string) []byte {
		return s.encoder.AppendRaw(buf, cmd, raw, ts)
	}, rawEventType)
}

type fragmentBuilder func(buf []byte, ts string) []byte

// enqueue builds a fragment into a pooled buffer and hands it to the writer
// goroutine. With the default "drop" policy a full channel discards the
// fragment; with "block" it waits until space is available or the session ends.
func (s *session) enqueue(build fragmentBuilder, eventType string) {
	buf := s.svc.pool.GetBytes()
	frag := build(buf[:0], formatRelativeTS(s.segmentStart(), time.Now()))
	if len(frag) == 0 {
		s.svc.pool.PutBytes(buf)
		return
	}
	if s.encoder.Ext() == ".jsonl" && s.svc.preview != nil {
		s.svc.preview.PublishEvent(s.roomID, frag)
	}
	if config.ReadOnly.DanmakuOverflowPolicy() == "block" {
		select {
		case s.msgCh <- frag:
		case <-s.ctx.Done():
			s.svc.pool.PutBytes(frag)
		}
	} else if config.ReadOnly.DanmakuOverflowPolicy() == "drop" {
		select {
		case s.msgCh <- frag:
		default:
			s.svc.pool.PutBytes(frag)
			s.svc.metrics.DanmakuMessageDropped(s.roomID, eventType)
			if dropped := s.dropped.Add(1); dropped == 1 || dropped%1000 == 0 {
				log.Warnf("房间 %d 弹幕写入通道已满，已累计丢弃 %d 条消息", s.roomID, dropped)
			}
		}
	} else {
		// should never reach here
		log.Errorf("房间 %d 未知弹幕溢出策略：%s", s.roomID, config.ReadOnly.DanmakuOverflowPolicy())
		s.svc.pool.PutBytes(frag)
	}
}

// writeLoop owns the danmaku writer pipeline: it consumes fragments, handles
// segment rotation and finalizes the file on shutdown.
func (s *session) writeLoop(videoPath string, segmentStart time.Time) {
	defer log.RecoverPanic(fmt.Sprintf("房间 %d 弹幕写入", s.roomID))
	defer close(s.done)
	defer s.svc.removeSession(s.roomID, s)

	// The recording context is canceled before the writer gets a chance to
	// consume the closed message channel. Keep a non-cancelable context for
	// the final footer and for draining the buffered writer.
	s.writerCtx = context.Background()
	s.openSegment(rotateRequest{videoPath: videoPath, segmentStart: segmentStart})

	for {
		select {
		case frag, ok := <-s.msgCh:
			if !ok {
				s.stopWriteLoop()
				return
			}
			s.writeFragment(frag)
		case req := <-s.rotateCh:
			if s.handleRotate(req) {
				return
			}
		case <-s.discardCh:
			// A Discard is always sent after the Rotate for the same video,
			// so take that rotation first or the sidecar would be opened
			// after its discard has already been applied.
			select {
			case req := <-s.rotateCh:
				if s.handleRotate(req) {
					return
				}
			default:
			}
			s.applyDiscards()
		}
	}
}

func (s *session) openSegment(req rotateRequest) {
	p := utils.SidecarPathForVideo(req.videoPath, s.encoder.Ext())
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		log.Errorf("房间 %d 创建弹幕目录失败：%v", s.roomID, err)
		return
	}

	writerPipeline := pipeline.New(
		processors.NewBufferedStreamWriter(
			p,
			processors.WithSkipSmallFlushThreshold(0),
			processors.WithBufferSize(config.ReadOnly.DanmakuWriterBufferSize()),
			processors.WithFlushPeriod(time.Duration(config.ReadOnly.DanmakuWriterFlushPeriodSecs())*time.Second),
			processors.WithSyncPeriod(time.Duration(config.ReadOnly.DanmakuWriterSyncPeriodSecs())*time.Second),
			processors.WithChanBufferSize(config.ReadOnly.DanmakuChanBufferSize()),
			processors.WithBytesPool(s.svc.pool),
			processors.WithMinPeriodicFlushBytes(config.ReadOnly.DanmakuWriterMinPeriodicFlushBytes()),
			processors.WithSequentialWrite(config.ReadOnly.SequentialWrite()),
			processors.WithOnBytesWritten(func(n int) {
				s.bytesWritten.Add(uint64(n))
				s.svc.metrics.AddDanmakuBytes(s.roomID, n)
			}),
		),
	)
	if err := writerPipeline.Open(s.writerCtx); err != nil {
		log.Errorf("房间 %d 创建弹幕文件失败：%v", s.roomID, err)
		return
	}

	s.writer = writerPipeline
	s.curPath = p
	s.segmentStartNano.Store(req.segmentStart.UnixNano())

	header := s.svc.pool.GetBytes()
	h := s.encoder.AppendHeader(header[:0], s.meta, req.segmentStart)
	if len(h) > 0 {
		if _, err := s.writer.Process(s.writerCtx, h); err != nil {
			log.Errorf("房间 %d 写入弹幕文件头失败：%v", s.roomID, err)
		}
	}
	s.svc.pool.PutBytes(h)
}

func (s *session) finalizeSegment() {
	if s.writer == nil {
		return
	}
	footer := s.svc.pool.GetBytes()
	f := s.encoder.AppendFooter(footer[:0])
	if len(f) > 0 {
		if _, err := s.writer.Process(s.writerCtx, f); err != nil {
			log.Errorf("房间 %d 写入弹幕文件尾失败：%v", s.roomID, err)
		}
	}
	s.svc.pool.PutBytes(f)

	// BufferedStreamWriterProcessor.Close drains its input queue, flushes
	// the buffered writer, syncs the file and closes the file descriptor.
	s.writer.Close()
	s.writer = nil
	log.Infof("房间 %d 弹幕文件已写入：%s", s.roomID, s.curPath)
}

func (s *session) writeFragment(frag []byte) {
	if s.writer != nil {
		if _, err := s.writer.Process(s.writerCtx, frag); err != nil {
			log.Errorf("房间 %d 写入弹幕失败：%v", s.roomID, err)
		}
	}
	s.svc.pool.PutBytes(frag)
}

// drainPending writes all currently queued fragments so messages that
// arrived before a rotation signal stay in the old segment's file.
// Returns true when the channel was closed (session ending).
func (s *session) drainPending() bool {
	for {
		select {
		case frag, ok := <-s.msgCh:
			if !ok {
				return true
			}
			s.writeFragment(frag)
		default:
			return false
		}
	}
}

func (s *session) stopWriteLoop() {
	s.finalizeSegment()
	s.exiting.Store(true)
	s.applyDiscards()
}

// handleRotate rotates to the requested segment. Returns true when the
// session ended while draining and the write loop must stop.
func (s *session) handleRotate(req rotateRequest) bool {
	if s.drainPending() {
		s.stopWriteLoop()
		return true
	}
	s.rotateSegment(req)
	return false
}

func (s *session) rotateSegment(req rotateRequest) {
	s.finalizeSegment()
	s.openSegment(req)
	// Applied after opening so a discard that targets the new segment hits it.
	s.applyDiscards()
}

func (s *session) queueDiscard(videoPath string) {
	s.pendingDiscards.Add(videoPath)
	select {
	case s.discardCh <- struct{}{}:
	default:
	}
}

func (s *session) applyDiscards() {
	for {
		paths := s.pendingDiscards.ToSlice()
		if len(paths) == 0 {
			return
		}
		for _, path := range paths {
			if !s.pendingDiscards.Remove(path) {
				continue
			}
			s.applyOneDiscard(path)
		}
	}
}

func (s *session) applyOneDiscard(videoPath string) {
	if s.writer != nil && utils.SidecarPathForVideo(videoPath, s.encoder.Ext()) == s.curPath {
		s.abandonCurrentSidecar()
		return
	}
	s.removeSidecarFile(videoPath)
}

func (s *session) abandonCurrentSidecar() {
	if s.writer == nil {
		return
	}
	path := s.curPath
	s.writer.Close()
	s.writer = nil
	s.curPath = ""
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Warnf("房间 %d 删除弹幕文件失败：%s err=%v", s.roomID, path, err)
	} else {
		log.Infof("房间 %d 已丢弃弹幕文件（视频分段未保留）：%s", s.roomID, path)
	}
}

func (s *session) removeSidecarFile(videoPath string) {
	p := utils.SidecarPathForVideo(videoPath, s.encoder.Ext())
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		log.Warnf("房间 %d 删除弹幕文件失败：%s err=%v", s.roomID, p, err)
	}
}
