package preview

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/bilirec/bilirec/internal/modules/rest"
	pvs "github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/pkg/logger"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
)

var log = logger.Named("preview-http")

type Controller struct {
	svc     *pvs.Service
	sseOnce fiber.Handler
}

func NewController(app *fiber.App, svc *pvs.Service) *Controller {
	c := &Controller{svc: svc}
	c.sseOnce = sse.New(sse.Config{
		HeartbeatInterval: 25 * time.Second,
		Handler:           c.sseStream,
	})
	g := app.Group("/preview/rooms/:roomID", rest.AdminOnly)
	g.Get("/info", c.info)
	g.Get("/media", c.media)
	g.Get("/events", c.events)
	return c
}

func (c *Controller) info(ctx fiber.Ctx) error {
	roomID, err := parseRoomID(ctx)
	if err != nil {
		return err
	}
	from, err := parseFromQuery(ctx)
	if err != nil {
		return err
	}
	info, err := c.svc.Info(roomID, from)
	if err != nil {
		return mapPreviewError(err)
	}
	disablePreviewHTTPCache(ctx)
	return ctx.JSON(info)
}

func (c *Controller) media(ctx fiber.Ctx) error {
	roomID, err := parseRoomID(ctx)
	if err != nil {
		return err
	}
	from, err := parseFromQuery(ctx)
	if err != nil {
		return err
	}
	media, err := c.svc.OpenMedia(roomID, from)
	if err != nil {
		return mapPreviewError(err)
	}
	disablePreviewHTTPCache(ctx)
	ctx.Set(fiber.HeaderContentType, media.MIME)
	ctx.Set("X-Preview-Start", strconv.FormatFloat(media.StartSec, 'f', -1, 64))
	ctx.Set("X-Preview-Edge", strconv.FormatFloat(media.EdgeSec, 'f', -1, 64))
	ctx.Set("X-Preview-Format", media.Format)
	return ctx.SendStream(media.Body)
}

func (c *Controller) events(ctx fiber.Ctx) error {
	roomID, err := parseRoomID(ctx)
	if err != nil {
		return err
	}
	from, err := parseFromQuery(ctx)
	if err != nil {
		return err
	}
	sub, err := c.svc.Subscribe(roomID, from)
	if err != nil {
		return mapPreviewError(err)
	}
	disablePreviewHTTPCache(ctx)
	ctx.Locals("previewSub", sub)
	ctx.Locals("previewRoom", roomID)
	return c.sseHandle(ctx)
}

func (c *Controller) sseHandle(ctx fiber.Ctx) error {
	return c.sseOnce(ctx)
}

func (c *Controller) sseStream(ctx fiber.Ctx, stream *sse.Stream) error {
	sub, ok1 := ctx.Locals("previewSub").(pvs.EventSub)
	roomID, ok2 := ctx.Locals("previewRoom").(int)
	if !ok1 || !ok2 {
		return fiber.ErrInternalServerError
	}
	defer sub.Leave()

	_ = stream.Comment("connected")
	if sub.HasFrom() {
		if err := sub.Replay(func(line []byte) error {
			return stream.Event(sse.Event{Data: line})
		}); err != nil {
			log.Warnf("房间 %d 预览事件回放失败：%v", roomID, err)
		}
	} else {
		c.sendCatchup(stream, roomID, sub)
	}

	for {
		select {
		case payload, ok := <-sub.C:
			if !ok {
				return nil
			}
			line := bytes.TrimRight(payload, "\r\n")
			if len(line) == 0 {
				continue
			}
			var data []byte
			if sub.HasFrom() {
				if !sub.AcceptLive(line) {
					continue
				}
				data = line
			} else {
				data = sub.Rebase(line)
			}
			if err := stream.Event(sse.Event{Data: data}); err != nil {
				return err
			}
		case <-stream.Done():
			return stream.Err()
		}
	}
}

func (c *Controller) sendCatchup(stream *sse.Stream, roomID int, sub pvs.EventSub) {
	lines, err := c.svc.Catchup(roomID)
	if err != nil {
		log.Warnf("房间 %d 预览弹幕回放读取失败：%v", roomID, err)
		return
	}
	for _, line := range lines {
		if err := stream.Event(sse.Event{Data: sub.Rebase(line)}); err != nil {
			return
		}
	}
}

func disablePreviewHTTPCache(ctx fiber.Ctx) {
	ctx.Set(fiber.HeaderCacheControl, "no-store, no-cache, must-revalidate")
	ctx.Set(fiber.HeaderPragma, "no-cache")
	ctx.Set(fiber.HeaderExpires, "0")
	ctx.Set("X-Accel-Buffering", "no")
}

func parseRoomID(ctx fiber.Ctx) (int, error) {
	roomID, err := strconv.Atoi(ctx.Params("roomID"))
	if err != nil || roomID <= 0 {
		return 0, fiber.NewError(fiber.StatusBadRequest, "无效的房间 ID")
	}
	return roomID, nil
}

func parseFromQuery(ctx fiber.Ctx) (*float64, error) {
	raw, present := ctx.Queries()["from"]
	if !present {
		return nil, nil
	}
	raw = strings.TrimSpace(raw)
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, fiber.NewError(fiber.StatusBadRequest, "无效的 from 参数")
	}
	return &v, nil
}

func mapPreviewError(err error) error {
	if errors.Is(err, pvs.ErrNotRecording) || errors.Is(err, pvs.ErrUnsupportedFormat) || errors.Is(err, pvs.ErrKeyframeTimeout) {
		return fiber.NewError(fiber.StatusConflict, err.Error())
	}
	return fiber.NewError(fiber.StatusInternalServerError, err.Error())
}
