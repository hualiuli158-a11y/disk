package handler

import (
	"errors"
	"net/http"

	"disk/internal/service"
	"disk/pkg/app"
	"disk/pkg/errcode"
	"disk/pkg/logger"

	"github.com/gin-gonic/gin"
)

type InstantUploadHandler struct {
	svc        *service.InstantUploadService
	baselogger *logger.Logger
}

func NewInstantUploadHandler(svc *service.InstantUploadService, baselogger *logger.Logger) *InstantUploadHandler {
	return &InstantUploadHandler{svc: svc, baselogger: baselogger}
}

type InstantUploadRequest struct {
	FolderID       uint64 `json:"folder_id" binding:"required"`
	Name           string `json:"name" binding:"required"`
	SHA256         string `json:"sha256" binding:"required"`
	ChallengeToken string `json:"challenge_token"`
	ProofSHA256    string `json:"proof_sha256"`
}

func (h *InstantUploadHandler) InstantUpload(c *gin.Context) {
	value, exists := c.Get("user_id")
	userID, valid := value.(uint64)
	if !exists || !valid || userID == 0 {
		app.NewResponse(c).ToErrorResponse(errcode.AuthenticationRequired)
		return
	}
	var req InstantUploadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		app.NewResponse(c).ToErrorResponse(errcode.InvalidParams)
		return
	}
	decision, err := h.svc.ProbeOrComplete(c.Request.Context(), service.InstantUploadInput{
		UserID:         userID,
		FolderID:       req.FolderID,
		Name:           req.Name,
		SHA256:         req.SHA256,
		ChallengeToken: req.ChallengeToken,
		ProofSHA256:    req.ProofSHA256,
	})
	switch {
	case errors.Is(err, service.ErrFolderUserNotFound):
		app.NewResponse(c).ToErrorResponse(errcode.AuthenticationRequired)
		return
	case errors.Is(err, service.ErrInstantProbeRateLimited):
		app.NewResponse(c).ToErrorResponse(errcode.TooManyRequests)
		return
	case errors.Is(err, service.ErrInvalidFileName):
		app.NewResponse(c).ToErrorResponse(errcode.ErrInvalidFileName)
		return
	case errors.Is(err, service.ErrInvalidSHA256),
		errors.Is(err, service.ErrInstantChallengeInvalid),
		errors.Is(err, service.ErrInstantProofInvalid):
		app.NewResponse(c).ToErrorResponse(errcode.InvalidParams)
		return
	case errors.Is(err, service.ErrUploadFolderNotFound):
		app.NewResponse(c).ToErrorResponse(errcode.ErrUploadFolderNotFound)
		return
	case errors.Is(err, service.ErrFileAlreadyExists):
		app.NewResponse(c).ToErrorResponse(errcode.ErrFileExists)
		return
	case errors.Is(err, service.ErrQuotaExceeded):
		app.NewResponse(c).ToErrorResponse(errcode.ErrQuotaExceeded)
		return
	case err != nil:
		h.baselogger.WithContext(c.Request.Context()).Errorf("instant upload failed: %v", err)
		app.NewResponse(c).ToErrorResponse(errcode.ErrUploadFileFailed)
		return
	}

	c.JSON(http.StatusOK, decision)
}
