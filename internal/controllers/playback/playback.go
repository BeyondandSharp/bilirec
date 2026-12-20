// Package playback exposes the playback progress REST API
// (docs/PLAN-PLAYBACK-PROGRESS.md §1.1, docs/INTERFACES.md §8.6).
package playback

import (
	"github.com/bilirec/bilirec/internal/modules/rest"
	"github.com/bilirec/bilirec/internal/services/playprogress"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/gofiber/fiber/v3"
)

var log = logger.Named("playback")

// Controller exposes GET/PUT/DELETE /playback/progress.
type Controller struct {
	svc *playprogress.Service
}

// NewController registers GET/PUT/DELETE /playback/progress. All routes are
// available to admin and viewer.
func NewController(app *fiber.App, svc *playprogress.Service) *Controller {
	c := &Controller{svc: svc}
	progress := app.Group("/playback", rest.RequiredRoles(rest.RoleAdmin, rest.RoleViewer))
	progress.Get("/progress", c.getProgress)
	progress.Put("/progress", c.saveProgress)
	progress.Delete("/progress", c.deleteProgress)
	return c
}

// @Summary Get playback progress
// @Description Returns the stored playback position for a recording file, or 404 when there is no record (docs/INTERFACES.md §8.6).
// @Tags playback
// @Security BearerAuth
// @Produce json
// @Param path query string true "Playback file path relative to OUTPUT_DIR"
// @Success 200 {object} ProgressResponse "Stored progress"
// @Failure 400 {string} string "Invalid path"
// @Failure 403 {string} string "Forbidden"
// @Failure 404 {string} string "No stored progress"
// @Failure 500 {string} string "Internal server error"
// @Router /playback/progress [get]
func (c *Controller) getProgress(ctx fiber.Ctx) error {
	progress, err := c.svc.Get(ctx.Query("path"))
	if err != nil {
		return mapProgressError(err)
	}
	if progress == nil {
		return fiber.NewError(fiber.StatusNotFound, "未找到播放进度")
	}
	return ctx.JSON(progressResponseFrom(*progress))
}

// @Summary Save playback progress
// @Description Stores the playback position for a recording file. Returns saved=false when the position counts as watched (the record is removed) or when progress memory is disabled (capacity 0).
// @Tags playback
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body SaveProgressRequest true "Progress to save"
// @Success 200 {object} SaveProgressResponse "Save result"
// @Failure 400 {string} string "Invalid request or progress"
// @Failure 403 {string} string "Forbidden"
// @Failure 500 {string} string "Internal server error"
// @Router /playback/progress [put]
func (c *Controller) saveProgress(ctx fiber.Ctx) error {
	var req SaveProgressRequest
	if err := ctx.Bind().Body(&req); err != nil {
		log.Warnf("无法解析播放进度保存请求：%v", err)
		return fiber.NewError(fiber.StatusBadRequest, "无效的请求数据")
	}
	saved, err := c.svc.Put(req.Path, req.PositionSec, req.DurationSec)
	if err != nil {
		return mapProgressError(err)
	}
	return ctx.JSON(SaveProgressResponse{Saved: saved})
}

// @Summary Delete playback progress
// @Description Removes the stored playback position for a recording file. Idempotent: returns 204 even when no record exists.
// @Tags playback
// @Security BearerAuth
// @Param path query string true "Playback file path relative to OUTPUT_DIR"
// @Success 204 {string} string "No content"
// @Failure 400 {string} string "Invalid path"
// @Failure 403 {string} string "Forbidden"
// @Failure 500 {string} string "Internal server error"
// @Router /playback/progress [delete]
func (c *Controller) deleteProgress(ctx fiber.Ctx) error {
	if err := c.svc.Delete(ctx.Query("path")); err != nil {
		return mapProgressError(err)
	}
	return ctx.SendStatus(fiber.StatusNoContent)
}

func mapProgressError(err error) error {
	if playprogress.IsValidationError(err) {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	log.Errorf("播放进度处理失败：%v", err)
	return fiber.ErrInternalServerError
}
