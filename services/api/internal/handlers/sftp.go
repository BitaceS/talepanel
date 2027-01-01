package handlers

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/BitaceS/talepanel/api/internal/middleware"
	"github.com/BitaceS/talepanel/api/internal/services"
)

// SFTPHandler serves a user's SFTP credentials (/auth/ssh-keys,
// /auth/sftp-password), the connection details of a server (/servers/:id/sftp)
// and the nodes' login checks (/nodes/:id/sftp/*).
type SFTPHandler struct {
	svc *services.SFTPService
	log *zap.Logger
}

// NewSFTPHandler wires the handler.
func NewSFTPHandler(svc *services.SFTPService, log *zap.Logger) *SFTPHandler {
	return &SFTPHandler{svc: svc, log: log}
}

// ListKeys handles GET /auth/ssh-keys.
func (h *SFTPHandler) ListKeys(c *gin.Context) {
	keys, err := h.svc.ListKeys(c.Request.Context(), mustUser(c).ID)
	if err != nil {
		h.log.Error("listing ssh keys failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list SSH keys"})
		return
	}
	pw, err := h.svc.PasswordStatus(c.Request.Context(), mustUser(c).ID)
	if err != nil {
		h.log.Error("reading sftp password status failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list SSH keys"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"keys": keys, "password": pw})
}

type addSSHKeyRequest struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

// AddKey handles POST /auth/ssh-keys.
func (h *SFTPHandler) AddKey(c *gin.Context) {
	var req addSSHKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	key, err := h.svc.AddKey(c.Request.Context(), mustUser(c).ID, req.Name, req.PublicKey)
	switch {
	case err == nil:
		c.JSON(http.StatusCreated, gin.H{"key": key})
	case errors.Is(err, services.ErrSSHKeyInvalid), errors.Is(err, services.ErrSSHKeyType):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "ssh_key_invalid"})
	case errors.Is(err, services.ErrSSHKeyName):
		c.JSON(http.StatusBadRequest, gin.H{"error": "the name must be 1 to 64 characters", "code": "ssh_key_name"})
	case errors.Is(err, services.ErrSSHKeyExists):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "ssh_key_exists"})
	case errors.Is(err, services.ErrSSHKeyLimit):
		c.JSON(http.StatusConflict, gin.H{"error": "you can add at most 20 SSH keys", "code": "ssh_key_limit"})
	default:
		h.log.Error("adding ssh key failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not add the SSH key"})
	}
}

// DeleteKey handles DELETE /auth/ssh-keys/:key_id.
func (h *SFTPHandler) DeleteKey(c *gin.Context) {
	keyID, ok := parseUUID(c, "key_id")
	if !ok {
		return
	}
	err := h.svc.DeleteKey(c.Request.Context(), mustUser(c).ID, keyID)
	switch {
	case err == nil:
		c.Status(http.StatusNoContent)
	case errors.Is(err, services.ErrSSHKeyNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	default:
		h.log.Error("deleting ssh key failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not remove the SSH key"})
	}
}

// NewPassword handles POST /auth/sftp-password. The password is in the
// response once and never again.
func (h *SFTPHandler) NewPassword(c *gin.Context) {
	pw, err := h.svc.NewPassword(c.Request.Context(), mustUser(c).ID)
	if err != nil {
		h.log.Error("creating sftp password failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create an SFTP password"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"password": pw})
}

// ClearPassword handles DELETE /auth/sftp-password.
func (h *SFTPHandler) ClearPassword(c *gin.Context) {
	if err := h.svc.ClearPassword(c.Request.Context(), mustUser(c).ID); err != nil {
		h.log.Error("removing sftp password failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not remove the SFTP password"})
		return
	}
	c.Status(http.StatusNoContent)
}

// ConnectionInfo handles GET /servers/:id/sftp (server.files).
func (h *SFTPHandler) ConnectionInfo(c *gin.Context) {
	serverID, ok := parseUUID(c, "id")
	if !ok {
		return
	}
	info, err := h.svc.ConnectionInfo(c.Request.Context(), mustUser(c), serverID)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"sftp": info})
	case errors.Is(err, services.ErrSFTPServerMissing):
		c.JSON(http.StatusNotFound, gin.H{"error": "server not found"})
	default:
		h.log.Error("loading sftp connection info failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load the SFTP details"})
	}
}

// daemonNode returns the node ID from the path after checking that the
// node's token belongs to it.
func daemonNode(c *gin.Context) (uuid.UUID, bool) {
	nodeID, ok := parseUUID(c, "id")
	if !ok {
		return uuid.Nil, false
	}
	authedID, _ := middleware.GetDaemonNodeID(c)
	if authedID != nodeID.String() {
		c.JSON(http.StatusForbidden, gin.H{"error": "token does not match node"})
		return uuid.Nil, false
	}
	return nodeID, true
}

// DaemonAuth handles POST /nodes/:id/sftp/auth: a node asks whether a login
// may proceed. 200 with the grant, or 403 without saying why.
func (h *SFTPHandler) DaemonAuth(c *gin.Context) {
	nodeID, ok := daemonNode(c)
	if !ok {
		return
	}
	var req services.SFTPAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	grant, err := h.svc.Authenticate(c.Request.Context(), nodeID, req)
	switch {
	case err == nil:
		c.JSON(http.StatusOK, grant)
	case errors.Is(err, services.ErrSFTPDenied):
		c.JSON(http.StatusForbidden, gin.H{"error": "access denied"})
	default:
		h.log.Error("sftp login check failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "login check failed"})
	}
}

// DaemonSessionCheck handles POST /nodes/:id/sftp/session: may an open
// session continue? {"allowed": bool}.
func (h *SFTPHandler) DaemonSessionCheck(c *gin.Context) {
	nodeID, ok := daemonNode(c)
	if !ok {
		return
	}
	var req services.SFTPSessionCheck
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	allowed, err := h.svc.CheckSession(c.Request.Context(), nodeID, req)
	if err != nil {
		h.log.Error("sftp session check failed", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session check failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"allowed": allowed})
}
